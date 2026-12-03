package cosmosstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/data/azcosmos"
	"github.com/ownlabs-dev/ablage"
)

// schemaDoc records the tables migrated in a partition.
type schemaDoc struct {
	ID     string                  `json:"id"`
	PK     string                  `json:"pk"`
	T      string                  `json:"t"`
	Tables map[string]ablage.Table `json:"tables"`
}

// Migrate implements ablage.Store. A table needs no creation; Migrate
// records the tables in the partition's schema document, gives existing
// rows the fields added since (NULL or the zero value), creates the guards
// of unique indexes added to existing tables and drops those of removed
// ones. It does not change the container; see UpdateIndexingPolicy.
func (s *Store) Migrate(ctx context.Context) error {
	if s.tx != nil {
		return errors.New("cosmosstore: Migrate in a transaction")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.sh.mu.Lock()
	tables, err := s.sh.cat.Tables()
	s.sh.mu.Unlock()
	if err != nil {
		return err
	}
	sd := schemaDoc{ID: schemaID, PK: s.sh.pkValue, T: schemaType, Tables: map[string]ablage.Table{}}
	var etag azcore.ETag
	s.sh.stats.pointReads.Add(1)
	r, err := s.sh.c.ReadItem(ctx, s.sh.pk, schemaID, nil)
	switch {
	case statusOf(err) == http.StatusNotFound:
	case err != nil:
		return err
	default:
		if err := json.Unmarshal(r.Value, &sd); err != nil {
			return fmt.Errorf("cosmosstore: schema document: %w", err)
		}
		etag = r.ETag
	}
	changed := false
	for _, t := range tables {
		old, ok := sd.Tables[t.Name]
		if ok && sameTable(old, t) {
			continue
		}
		changed = true
		if ok {
			if err := s.evolve(ctx, old, t); err != nil {
				return err
			}
		}
		sd.Tables[t.Name] = t
	}
	if changed {
		body, err := json.Marshal(sd)
		if err != nil {
			return err
		}
		if etag == "" {
			_, err = s.sh.c.CreateItem(ctx, s.sh.pk, body, nil)
		} else {
			_, err = s.sh.c.ReplaceItem(ctx, s.sh.pk, schemaID, body, &azcosmos.ItemOptions{IfMatchEtag: &etag})
		}
		if err != nil {
			return fmt.Errorf("cosmosstore: write schema document: %w", err)
		}
	}
	s.sh.mu.Lock()
	for _, t := range tables {
		s.sh.migrated[t.Name] = t
	}
	s.sh.mu.Unlock()
	return nil
}

func sameTable(a, b ablage.Table) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Equal(x, y)
}

// evolve brings the rows of a table migrated as old to the definition t.
func (s *Store) evolve(ctx context.Context, old, t ablage.Table) error {
	x := newTxn(s.sh)
	var added []ablage.Field
	for _, f := range t.Fields {
		if _, ok := old.Field(f.Name); ok {
			continue
		}
		if f.Ref != "" && !f.Nullable {
			return fmt.Errorf("cosmosstore: cannot add the reference %s.%s to an existing table (make it nullable)", t.Name, f.Name)
		}
		added = append(added, f)
	}
	b := newBuilder(t)
	sql := "SELECT * FROM c WHERE c.t = " + b.param(t.Name)
	var docs []doc
	if err := x.query(ctx, sql, b.params, func(d doc) error { docs = append(docs, d); return nil }); err != nil {
		return err
	}
	// Backfill the added fields.
	if len(added) > 0 {
		var ops []batchOp
		for _, d := range docs {
			for _, f := range added {
				var v any
				if !f.Nullable {
					v = f.Zero()
				}
				if d.V == nil {
					d.V = map[string]json.RawMessage{}
				}
				d.V[f.Name] = encode(f.Type, v)
			}
			etag := azcore.ETag(d.ETag)
			d.ETag = ""
			body, err := json.Marshal(d)
			if err != nil {
				return err
			}
			ops = append(ops, batchOp{kind: opReplace, id: d.ID, body: body, etag: etag})
		}
		if err := x.executeAll(ctx, ops); err != nil {
			return fmt.Errorf("cosmosstore: add fields to %s: %w", t.Name, err)
		}
	}
	// Guards of unique indexes: create those of new indexes, drop those of
	// removed ones.
	key := func(t ablage.Table) map[string][]string {
		m := map[string][]string{}
		for _, f := range uniqueIndexes(t) {
			m[joinFields(f)] = f
		}
		return m
	}
	oldIx, newIx := key(old), key(t)
	var ops []batchOp
	for ix := range oldIx {
		if _, ok := newIx[ix]; ok {
			continue
		}
		b := newBuilder(t)
		sql := "SELECT * FROM c WHERE c.t = " + b.param(guardType) + " AND c.tb = " + b.param(t.Name) + " AND c.ix = " + b.param(ix)
		err := x.query(ctx, sql, b.params, func(d doc) error {
			ops = append(ops, batchOp{kind: opDelete, id: d.ID})
			return nil
		})
		if err != nil {
			return err
		}
	}
	for ix, fields := range newIx {
		if _, ok := oldIx[ix]; ok {
			continue
		}
		claimed := map[string]bool{}
		for _, d := range docs {
			row, err := rowOf(t, d)
			if err != nil {
				return err
			}
			g := guardID(t, fields, row)
			if g == "" {
				continue
			}
			if claimed[g] {
				return fmt.Errorf("%w: cannot add the unique index %s%v: values are taken twice", ablage.ErrDuplicate, t.Name, fields)
			}
			claimed[g] = true
			body, _ := json.Marshal(doc{ID: g, PK: s.sh.pkValue, T: guardType, R: d.R, TB: t.Name, IX: ix})
			ops = append(ops, batchOp{kind: opUpsert, id: g, body: body}) // upsert: a rerun after a failure finds some already
		}
	}
	return x.executeAll(ctx, ops)
}

// executeAll runs operations in batches; it is not atomic. Only Migrate
// uses it, whose steps can be run again.
func (x *txn) executeAll(ctx context.Context, ops []batchOp) error {
	for len(ops) > 0 {
		n := min(len(ops), maxBatchOps)
		if err := x.execute(ctx, ops[:n]); err != nil {
			return err
		}
		ops = ops[n:]
	}
	return nil
}

// IndexingPolicy returns the indexing policy for a container holding the
// given tables (pass every table of every store in the container). It
// indexes everything but JSON fields, which are never filtered on, and adds
// composite indexes for ordering by each declared index in both directions
// with the id as the last key: Cosmos DB needs a composite index for every
// ORDER BY over more than one property. Ordering by a field without an
// index fails on Cosmos DB (the emulator does not check this).
func IndexingPolicy(tables ...ablage.Table) *azcosmos.IndexingPolicy {
	p := &azcosmos.IndexingPolicy{
		Automatic:     true,
		IndexingMode:  azcosmos.IndexingModeConsistent,
		IncludedPaths: []azcosmos.IncludedPath{{Path: "/*"}},
		ExcludedPaths: []azcosmos.ExcludedPath{{Path: `/"_etag"/?`}},
	}
	jsonOnly := map[string]bool{}
	for _, t := range tables {
		for _, f := range t.Fields {
			if prev, ok := jsonOnly[f.Name]; !ok || prev {
				jsonOnly[f.Name] = f.Type == ablage.JSON
			}
		}
	}
	for _, name := range sortedKeys(jsonOnly) {
		if jsonOnly[name] {
			p.ExcludedPaths = append(p.ExcludedPaths, azcosmos.ExcludedPath{Path: "/v/" + name + "/?"})
		}
	}
	seen := map[string]bool{}
	for _, t := range tables {
		for _, ix := range t.AllIndexes() {
			for _, order := range []azcosmos.CompositeIndexOrder{azcosmos.CompositeIndexAscending, azcosmos.CompositeIndexDescending} {
				var c []azcosmos.CompositeIndex
				for _, f := range ix.Fields {
					c = append(c, azcosmos.CompositeIndex{Path: "/v/" + f, Order: order})
				}
				c = append(c, azcosmos.CompositeIndex{Path: "/r", Order: order})
				k, _ := json.Marshal(c)
				if !seen[string(k)] {
					seen[string(k)] = true
					p.CompositeIndexes = append(p.CompositeIndexes, c)
				}
			}
		}
	}
	return p
}

// UpdateIndexingPolicy sets the container's indexing policy to
// IndexingPolicy(tables...) if it differs, and reports whether it did.
// Changing it makes Cosmos DB rebuild indexes in the background, which
// costs RU: call it on deploy, not on every start. Migrate does not call
// it. (The vNext emulator images on PostgreSQL 18 fail every query on a
// container after its properties were replaced, see
// https://github.com/Azure/azure-cosmos-db-emulator-docker/issues/393:
// do not call it against the emulator.)
func UpdateIndexingPolicy(ctx context.Context, c *azcosmos.ContainerClient, tables ...ablage.Table) (bool, error) {
	r, err := c.Read(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("cosmosstore: read container: %w", err)
	}
	props := *r.ContainerProperties
	want := IndexingPolicy(tables...)
	a, _ := json.Marshal(props.IndexingPolicy)
	b, _ := json.Marshal(want)
	if bytes.Equal(a, b) {
		return false, nil
	}
	props.IndexingPolicy = want
	if _, err := c.Replace(ctx, props, nil); err != nil {
		return false, fmt.Errorf("cosmosstore: update indexing policy: %w", err)
	}
	return true, nil
}
