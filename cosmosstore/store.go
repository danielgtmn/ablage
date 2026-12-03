// Package cosmosstore keeps ablage tables in Azure Cosmos DB (API for
// NoSQL). It passes the conformance suite (storetest) against the Cosmos
// DB emulator. It is its own Go module, so only apps that use it depend on
// the Azure SDK.
//
// # Layout
//
// A Store lives in one container and one logical partition: every document
// carries the partition key value given to New (for example a tenant), and
// all tables of the store share it. That makes every operation a
// single-partition operation and lets a transaction commit as one
// transactional batch. A logical partition holds at most 20 GB and serves
// at most 10,000 RU/s. Create the container with CreateContainer, which
// also sets the indexing policy the tables need (see IndexingPolicy).
//
// # Transactions
//
// Writes are buffered in the client and committed with optimistic
// concurrency (ETags) as one transactional batch: a write fails with
// ablage.ErrStale if a row it changes was changed by someone else since it
// was read. Operations outside Tx retry such conflicts (WithRetries).
// Reads inside a transaction see its own writes; they are not repeatable
// (read committed).
//
// Cosmos DB takes at most 100 operations (and 2 MB) in one batch, so a
// transaction, or an operation outside one such as an Update matching many
// rows, can write at most 100 documents: each row once, plus one for each
// unique value it sets or releases and one for each row its new
// references point to. Beyond that it fails with ablage.ErrTooLarge and
// writes nothing (see ablage.Limiter).
//
// # References
//
// A write checks that its references exist and touches the referenced
// rows in the same batch (WithoutReferenceTouches turns this off), so a
// row deleted concurrently cannot leave a dangling reference.
//
// # Cost
//
// Lookups by id, also within a scope, are point reads (1 RU for a small
// document). A single Insert outside a transaction is one batch without
// reads. Unique values are claimed with small guard documents, which also
// make UpsertOn two point reads. Stats counts the requests a Store made.
// Aggregate reads only the fields it needs and computes in the client.
// Offset is executed by Cosmos DB, which charges for the skipped rows.
package cosmosstore

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/data/azcosmos"
	"github.com/ownlabs-dev/ablage"
)

// Store is an ablage.Store in a Cosmos DB container.
type Store struct {
	sh *shared
	tx *txn // nil outside a transaction
}

type shared struct {
	c         *azcosmos.ContainerClient
	pkValue   string
	pk        azcosmos.PartitionKey
	retries   int
	looseRefs bool

	mu       sync.Mutex
	cat      ablage.Catalog
	migrated map[string]ablage.Table

	stats counters
}

// Option configures a Store.
type Option func(*shared)

// WithRetries sets how often an operation outside Tx is retried after a
// conflicting concurrent write (default 3).
func WithRetries(n int) Option { return func(s *shared) { s.retries = n } }

// WithoutReferenceTouches stops writes from touching the rows their
// references point to. A touch is a small patch in the same batch that
// makes a concurrent delete of the referenced row fail and start over; it
// costs a write of the referenced row (RU in proportion to its size) and
// makes concurrent updates of that row retry. Without it, a row deleted at
// the same time as a row referencing it is written can leave a dangling
// reference. A single Insert outside a transaction still checks the
// reference with a touch, as it reads nothing before.
func WithoutReferenceTouches() Option { return func(s *shared) { s.looseRefs = true } }

// New returns a store keeping its tables in container c, in the logical
// partition partition. The container must be partitioned on /pk; see
// CreateContainer.
func New(c *azcosmos.ContainerClient, partition string, opts ...Option) (*Store, error) {
	if partition == "" {
		return nil, errors.New("cosmosstore: empty partition key value")
	}
	sh := &shared{c: c, pkValue: partition, pk: azcosmos.NewPartitionKeyString(partition), retries: 3, migrated: map[string]ablage.Table{}}
	for _, o := range opts {
		o(sh)
	}
	return &Store{sh: sh}, nil
}

// Partition returns the partition key value of the store.
func (s *Store) Partition() string { return s.sh.pkValue }

// PartitionKeyPath is the partition key path containers of cosmosstore use.
const PartitionKeyPath = "/pk"

// CreateContainer creates a container for stores, if it does not exist,
// with the indexing policy for tables (see IndexingPolicy). throughput is
// in RU/s (0: the database's shared throughput).
func CreateContainer(ctx context.Context, db *azcosmos.DatabaseClient, id string, throughput int32, tables ...ablage.Table) (*azcosmos.ContainerClient, error) {
	props := azcosmos.ContainerProperties{
		ID:                     id,
		PartitionKeyDefinition: azcosmos.PartitionKeyDefinition{Paths: []string{PartitionKeyPath}},
		IndexingPolicy:         IndexingPolicy(tables...),
	}
	var o *azcosmos.CreateContainerOptions
	if throughput > 0 {
		tp := azcosmos.NewManualThroughputProperties(throughput)
		o = &azcosmos.CreateContainerOptions{ThroughputProperties: &tp}
	}
	_, err := db.CreateContainer(ctx, props, o)
	if err != nil && statusOf(err) != http.StatusConflict {
		return nil, err
	}
	return db.NewContainer(id)
}

// MaxWrites implements ablage.Limiter: Cosmos DB takes at most 100
// operations in one transactional batch. Each row written counts once,
// plus once for each unique value it sets or releases and once for each
// row its new references point to (see WithoutReferenceTouches).
func (s *Store) MaxWrites() int { return maxBatchOps }

var (
	_ ablage.Limiter        = (*Store)(nil)
	_ ablage.Store          = (*Store)(nil)
	_ ablage.Aggregator     = (*Store)(nil)
	_ ablage.UniqueUpserter = (*Store)(nil)
)

// Stats counts the requests a store (and its transactions) sent.
type Stats struct {
	PointReads    int64   // reads of one document by id
	Queries       int64   // query pages
	QueryItems    int64   // documents returned by queries
	Batches       int64   // transactional batches
	BatchOps      int64   // operations in them
	RequestCharge float64 // RU reported by Cosmos DB (the emulator reports no real values)
}

type counters struct {
	pointReads, queries, queryItems, batches, batchOps atomic.Int64
	charge                                             atomic.Uint64 // RU * 1000
}

func (c *counters) addCharge(ru float32) { c.charge.Add(uint64(ru * 1000)) }

// Stats returns the requests sent so far.
func (s *Store) Stats() Stats {
	c := &s.sh.stats
	return Stats{
		PointReads: c.pointReads.Load(), Queries: c.queries.Load(), QueryItems: c.queryItems.Load(),
		Batches: c.batches.Load(), BatchOps: c.batchOps.Load(), RequestCharge: float64(c.charge.Load()) / 1000,
	}
}

// Declare implements ablage.Store.
func (s *Store) Declare(tables ...ablage.Table) error {
	if s.tx != nil {
		return errors.New("cosmosstore: Declare in a transaction")
	}
	s.sh.mu.Lock()
	defer s.sh.mu.Unlock()
	return s.sh.cat.Declare(tables...)
}

// table returns a declared and migrated table.
func (sh *shared) table(name string) (ablage.Table, error) {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	t, err := sh.cat.Table(name)
	if err != nil {
		return t, err
	}
	if _, ok := sh.migrated[name]; !ok {
		return t, fmt.Errorf("cosmosstore: table %s does not exist yet (run Migrate)", name)
	}
	return t, nil
}

func (sh *shared) referencing(table string) []ablage.RefField {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	return sh.cat.Referencing(table)
}

// run executes one operation. Outside a transaction it gets a transaction
// of its own, committed at the end and retried on conflicts; inside, a
// failed operation leaves the transaction as it was before.
func (s *Store) run(ctx context.Context, fn func(x *txn) error) error {
	return s.runOp(ctx, false, fn)
}

// runOp is run; blind marks a single Insert (see txn.blind).
func (s *Store) runOp(ctx context.Context, blind bool, fn func(x *txn) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.tx != nil {
		if s.tx.done {
			return errors.New("cosmosstore: the transaction has ended (use the outer store)")
		}
		sp := s.tx.savepoint()
		if err := fn(s.tx); err != nil {
			s.tx.rollbackTo(sp)
			return err
		}
		return nil
	}
	for attempt := 0; ; attempt++ {
		x := newTxn(s.sh)
		x.blind = blind
		err := fn(x)
		if err == nil {
			err = x.commit(ctx)
		}
		if err == nil || !errors.Is(err, ablage.ErrStale) || attempt >= s.sh.retries {
			return err
		}
	}
}

// Tx implements ablage.Store.
func (s *Store) Tx(ctx context.Context, fn func(tx ablage.Store) error) error {
	if s.tx != nil {
		return fn(s)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	child := &Store{sh: s.sh, tx: newTxn(s.sh)}
	defer func() { child.tx.done = true }()
	if err := fn(child); err != nil {
		return err
	}
	child.tx.done = true
	return child.tx.commit(ctx)
}

// Insert implements ablage.Store.
func (s *Store) Insert(ctx context.Context, table string, row ablage.Row) error {
	t, err := s.sh.table(table)
	if err != nil {
		return err
	}
	row, err = t.CheckInsert(row)
	if err != nil {
		return err
	}
	return s.runOp(ctx, true, func(x *txn) error { return x.insert(ctx, t, row) })
}

// Upsert implements ablage.Store.
func (s *Store) Upsert(ctx context.Context, table string, row, update ablage.Row, where ablage.Cond) (bool, error) {
	return s.UpsertOn(ctx, table, []string{"id"}, row, update, where)
}

// UpsertOn implements ablage.UniqueUpserter. The conflicting row is found
// through the guard document of the index: two point reads.
func (s *Store) UpsertOn(ctx context.Context, table string, on []string, row, update ablage.Row, where ablage.Cond) (bool, error) {
	t, err := s.sh.table(table)
	if err != nil {
		return false, err
	}
	if on, err = t.CheckConflict(on); err != nil {
		return false, err
	}
	if row, err = t.CheckInsert(row); err != nil {
		return false, err
	}
	if update, err = t.CheckUpdate(update); err != nil {
		return false, err
	}
	if where, err = t.CheckCond(where); err != nil {
		return false, err
	}
	var matched bool
	err = s.run(ctx, func(x *txn) error {
		matched = false
		var have *entry
		if on[0] == "id" {
			e, err := x.load(ctx, t, rowDocID(t.Name, row["id"].(string)))
			if err != nil {
				return err
			}
			if e.row != nil {
				have = e
			}
		} else if g := guardID(t, on, row); g != "" {
			ge, err := x.loadGuard(ctx, g)
			if err != nil {
				return err
			}
			if ge.exists() {
				e, err := x.load(ctx, t, rowDocID(t.Name, ge.owner))
				if err != nil {
					return err
				}
				if e.row == nil {
					return fmt.Errorf("cosmosstore: the guard %s points to the missing %s %q", g, t.Name, ge.owner)
				}
				have = e
			}
		}
		if have == nil {
			matched = true
			return x.insert(ctx, t, row)
		}
		if !where.Match(have.row) {
			return nil
		}
		matched = true
		if len(update) == 0 {
			return nil
		}
		return x.update(ctx, t, have, update)
	})
	return matched, err
}

// Find implements ablage.Store.
func (s *Store) Find(ctx context.Context, table string, q ablage.Query) ([]ablage.Row, error) {
	t, err := s.sh.table(table)
	if err != nil {
		return nil, err
	}
	if q, err = t.CheckQuery(q); err != nil {
		return nil, err
	}
	var out []ablage.Row
	err = s.run(ctx, func(x *txn) error {
		list, err := x.find(ctx, t, q)
		if err != nil {
			return err
		}
		out = make([]ablage.Row, len(list))
		for i, e := range list {
			out[i] = e.row.Clone()
		}
		return nil
	})
	return out, err
}

// Count implements ablage.Store.
func (s *Store) Count(ctx context.Context, table string, where ablage.Cond) (int64, error) {
	t, err := s.sh.table(table)
	if err != nil {
		return 0, err
	}
	if where, err = t.CheckCond(where); err != nil {
		return 0, err
	}
	var n int64
	err = s.run(ctx, func(x *txn) error {
		n, err = x.count(ctx, t, where)
		return err
	})
	return n, err
}

// Update implements ablage.Store.
func (s *Store) Update(ctx context.Context, table string, set ablage.Row, where ablage.Cond) (int64, error) {
	t, err := s.sh.table(table)
	if err != nil {
		return 0, err
	}
	if set, err = t.CheckUpdate(set); err != nil {
		return 0, err
	}
	if len(set) == 0 {
		return 0, fmt.Errorf("cosmosstore: update of %s sets nothing", table)
	}
	if where, err = t.CheckCond(where); err != nil {
		return 0, err
	}
	var n int64
	err = s.run(ctx, func(x *txn) error {
		list, err := x.find(ctx, t, ablage.Query{Where: where, OrderBy: []ablage.Order{ablage.Asc("id")}})
		if err != nil {
			return err
		}
		n = int64(len(list))
		// Row by row in id order, each checked right away, as SQL does.
		for _, e := range list {
			if err := x.update(ctx, t, e, set); err != nil {
				return err
			}
		}
		return nil
	})
	return n, err
}

// Delete implements ablage.Store.
func (s *Store) Delete(ctx context.Context, table string, where ablage.Cond) (int64, error) {
	t, err := s.sh.table(table)
	if err != nil {
		return 0, err
	}
	if where, err = t.CheckCond(where); err != nil {
		return 0, err
	}
	var n int64
	err = s.run(ctx, func(x *txn) error {
		list, err := x.find(ctx, t, ablage.Query{Where: where, OrderBy: []ablage.Order{ablage.Asc("id")}})
		if err != nil {
			return err
		}
		n = int64(len(list))
		return x.delete(ctx, t, list)
	})
	return n, err
}

// Aggregate implements ablage.Aggregator. It reads the fields it needs of
// the matching rows and aggregates in the client.
func (s *Store) Aggregate(ctx context.Context, table string, a ablage.Aggregation) ([]ablage.Row, error) {
	t, err := s.sh.table(table)
	if err != nil {
		return nil, err
	}
	if a, err = t.CheckAggregation(a); err != nil {
		return nil, err
	}
	var out []ablage.Row
	err = s.run(ctx, func(x *txn) error {
		// Only the fields the aggregation needs, including those of the
		// condition (filtered in the client for long In lists).
		fields := append(append([]string{}, a.GroupBy...), a.Where.Fields()...)
		for _, v := range a.Values {
			if v.Field != "" {
				fields = append(fields, v.Field)
			}
		}
		list, err := x.findFields(ctx, t, ablage.Query{Where: a.Where}, fields)
		if err != nil {
			return err
		}
		rows := make([]ablage.Row, len(list))
		for i, e := range list {
			rows[i] = e.row
		}
		out, err = a.Apply(rows)
		return err
	})
	return out, err
}

func statusOf(err error) int {
	var re *azcore.ResponseError
	if errors.As(err, &re) {
		return re.StatusCode
	}
	return 0
}
