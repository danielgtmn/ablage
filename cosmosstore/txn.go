package cosmosstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/data/azcosmos"
	"github.com/ownlabs-dev/ablage"
)

// txn buffers the writes of a transaction (or of one operation outside
// one) and commits them as transactional batches.
type txn struct {
	sh      *shared
	overlay map[string]*entry // written documents by id
	order   []string          // ids in the order first written
	undo    []undoRec
	done    bool
	// blind: a single Insert outside a transaction. It reads nothing first;
	// the batch checks everything: creating a taken id or unique value
	// fails with 409, and the touch of a missing referenced row with 404.
	blind   bool
	touches []touch
}

// touch is a patch of a referenced row in the commit batch. It fails if
// the row is gone, and it changes the row's ETag, so a concurrent delete
// of the row (which is conditional on the ETag it read) fails and starts
// over, then finding the new reference.
type touch struct {
	id  string
	err error // the error if the row is gone
}

// savepoint is the state of a transaction before an operation.
type savepoint struct{ undo, touches int }

func (x *txn) savepoint() savepoint { return savepoint{len(x.undo), len(x.touches)} }

// entry is a document as this transaction sees it. Entries are never
// changed in place; put stores a new one.
type entry struct {
	id       string
	table    string     // rows: the table; guards: ""
	row      ablage.Row // rows: the content, nil if absent
	owner    string     // guards: the row claiming the value, "" if absent
	tb, ix   string     // guards: table and index fields
	onServer bool       // a version exists on the server
	etag     azcore.ETag
}

func (e *entry) guard() bool { return e.table == "" }

func (e *entry) exists() bool {
	if e.guard() {
		return e.owner != ""
	}
	return e.row != nil
}

type undoRec struct {
	id   string
	prev *entry
}

func newTxn(sh *shared) *txn { return &txn{sh: sh, overlay: map[string]*entry{}} }

func (x *txn) put(e *entry) {
	prev := x.overlay[e.id]
	x.undo = append(x.undo, undoRec{e.id, prev})
	if prev == nil {
		x.order = append(x.order, e.id)
	}
	x.overlay[e.id] = e
}

func (x *txn) rollbackTo(sp savepoint) {
	x.touches = x.touches[:sp.touches]
	mark := sp.undo
	for i := len(x.undo) - 1; i >= mark; i-- {
		u := x.undo[i]
		if u.prev == nil {
			delete(x.overlay, u.id)
		} else {
			x.overlay[u.id] = u.prev
		}
	}
	x.undo = x.undo[:mark]
}

// read fetches a document by id: a point read.
func (x *txn) read(ctx context.Context, id string) (doc, bool, error) {
	x.sh.stats.pointReads.Add(1)
	r, err := x.sh.c.ReadItem(ctx, x.sh.pk, id, nil)
	if statusOf(err) == http.StatusNotFound {
		return doc{}, false, nil
	}
	if err != nil {
		return doc{}, false, err
	}
	x.sh.stats.addCharge(r.RequestCharge)
	var d doc
	if err := json.Unmarshal(r.Value, &d); err != nil {
		return d, false, err
	}
	d.ETag = string(r.ETag)
	return d, true, nil
}

// load returns the row document id of table t.
func (x *txn) load(ctx context.Context, t ablage.Table, id string) (*entry, error) {
	if e := x.overlay[id]; e != nil {
		return e, nil
	}
	d, ok, err := x.read(ctx, id)
	if err != nil || !ok {
		return &entry{id: id, table: t.Name}, err
	}
	return x.entryOf(t, d)
}

func (x *txn) entryOf(t ablage.Table, d doc) (*entry, error) {
	row, err := rowOf(t, d)
	if err != nil {
		return nil, err
	}
	return &entry{id: d.ID, table: t.Name, row: row, onServer: true, etag: azcore.ETag(d.ETag)}, nil
}

func (x *txn) loadGuard(ctx context.Context, id string) (*entry, error) {
	if e := x.overlay[id]; e != nil {
		return e, nil
	}
	d, ok, err := x.read(ctx, id)
	if err != nil || !ok {
		return &entry{id: id}, err
	}
	return &entry{id: id, owner: d.R, tb: d.TB, ix: d.IX, onServer: true, etag: azcore.ETag(d.ETag)}, nil
}

// idEq returns the id a condition requires, if it requires one.
func idEq(c ablage.Cond) (string, bool) {
	switch c.Op {
	case ablage.OpEq:
		if c.Field == "id" {
			return c.Value.(string), true
		}
	case ablage.OpAnd:
		for _, x := range c.Conds {
			if id, ok := idEq(x); ok {
				return id, true
			}
		}
	}
	return "", false
}

// find returns the rows matching a checked query, with the writes of the
// transaction applied.
func (x *txn) find(ctx context.Context, t ablage.Table, q ablage.Query) ([]*entry, error) {
	return x.findFields(ctx, t, q, nil)
}

// findFields is find; with fields, rows read from the server hold only
// those fields (others are NULL or zero) and must not be written back.
func (x *txn) findFields(ctx context.Context, t ablage.Table, q ablage.Query, fields []string) ([]*entry, error) {
	// A row by id: a point read instead of a query.
	if id, ok := idEq(q.Where); ok {
		e, err := x.load(ctx, t, rowDocID(t.Name, id))
		if err != nil {
			return nil, err
		}
		var list []*entry
		if e.row != nil && q.Where.Match(e.row) {
			list = append(list, e)
		}
		return window(list, q), nil
	}
	var mine []*entry
	for _, id := range x.order {
		if e := x.overlay[id]; e != nil && e.table == t.Name && !slices.Contains(mine, e) {
			mine = append(mine, e)
		}
	}
	b := newBuilder(t)
	sel := "*"
	if fields != nil {
		parts := []string{`"id": c.id`, `"r": c.r`}
		seen := map[string]bool{"id": true}
		for _, f := range fields {
			if !seen[f] {
				seen[f] = true
				parts = append(parts, `"`+f+`": `+path(f))
			}
		}
		sel = `VALUE {` + parts[0] + `, ` + parts[1] + `, "v": {` + strings.Join(parts[2:], ", ") + `}}`
	}
	sql := "SELECT " + sel + " FROM c WHERE c.t = " + b.param(t.Name) + " AND " + b.where(q.Where) + orderBy(q)
	exact := b.exact && len(mine) == 0
	switch {
	case exact && (q.Limit > 0 || q.Offset > 0):
		limit := q.Limit
		if limit == 0 {
			limit = math.MaxInt32
		}
		sql += fmt.Sprintf(" OFFSET %d LIMIT %d", q.Offset, limit)
	case b.exact && q.Limit > 0:
		sql += fmt.Sprintf(" OFFSET 0 LIMIT %d", q.Offset+q.Limit+len(mine))
	}
	var list []*entry
	err := x.query(ctx, sql, b.params, func(d doc) error {
		if x.overlay[d.ID] != nil {
			return nil
		}
		e, err := x.entryOf(t, d)
		if err != nil {
			return err
		}
		if b.exact || q.Where.Match(e.row) {
			list = append(list, e)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if exact {
		return list, nil
	}
	for _, e := range mine {
		if e.row != nil && q.Where.Match(e.row) {
			list = append(list, e)
		}
	}
	slices.SortFunc(list, func(a, b *entry) int {
		switch {
		case q.Less(a.row, b.row):
			return -1
		case q.Less(b.row, a.row):
			return 1
		}
		return 0
	})
	return window(list, q), nil
}

func window(list []*entry, q ablage.Query) []*entry {
	list = list[min(q.Offset, len(list)):]
	if q.Limit > 0 && len(list) > q.Limit {
		list = list[:q.Limit]
	}
	return list
}

func (x *txn) query(ctx context.Context, sql string, params []azcosmos.QueryParameter, fn func(doc) error) error {
	p := x.sh.c.NewQueryItemsPager(sql, x.sh.pk, &azcosmos.QueryOptions{QueryParameters: params, PageSizeHint: 1000})
	for p.More() {
		r, err := p.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("cosmosstore: query %s: %w", sql, err)
		}
		x.sh.stats.queries.Add(1)
		x.sh.stats.queryItems.Add(int64(len(r.Items)))
		x.sh.stats.addCharge(r.RequestCharge)
		for _, it := range r.Items {
			var d doc
			if err := json.Unmarshal(it, &d); err != nil {
				return err
			}
			if err := fn(d); err != nil {
				return err
			}
		}
	}
	return nil
}

func (x *txn) count(ctx context.Context, t ablage.Table, where ablage.Cond) (int64, error) {
	b := newBuilder(t)
	sql := "SELECT VALUE COUNT(1) FROM c WHERE c.t = " + b.param(t.Name) + " AND " + b.where(where)
	mine := false
	for _, e := range x.overlay {
		mine = mine || e.table == t.Name
	}
	if _, byID := idEq(where); mine || byID || !b.exact {
		list, err := x.find(ctx, t, ablage.Query{Where: where})
		return int64(len(list)), err
	}
	p := x.sh.c.NewQueryItemsPager(sql, x.sh.pk, &azcosmos.QueryOptions{QueryParameters: b.params})
	var n int64
	for p.More() {
		r, err := p.NextPage(ctx)
		if err != nil {
			return 0, fmt.Errorf("cosmosstore: count %s: %w", sql, err)
		}
		x.sh.stats.queries.Add(1)
		x.sh.stats.addCharge(r.RequestCharge)
		for _, it := range r.Items {
			var k int64
			if err := json.Unmarshal(it, &k); err != nil {
				return 0, err
			}
			n += k
		}
	}
	return n, nil
}

func (x *txn) insert(ctx context.Context, t ablage.Table, row ablage.Row) error {
	id := row["id"].(string)
	e := &entry{id: rowDocID(t.Name, id), table: t.Name}
	if !x.blind {
		var err error
		if e, err = x.load(ctx, t, e.id); err != nil {
			return err
		}
		if e.row != nil {
			return fmt.Errorf("%w: %s id %q", ablage.ErrDuplicate, t.Name, id)
		}
	}
	if err := x.claim(ctx, t, nil, row); err != nil {
		return err
	}
	if err := x.checkRefs(ctx, t, nil, row); err != nil {
		return err
	}
	x.put(&entry{id: e.id, table: t.Name, row: row.Clone(), onServer: e.onServer, etag: e.etag})
	return nil
}

func (x *txn) update(ctx context.Context, t ablage.Table, e *entry, set ablage.Row) error {
	if cur := x.overlay[e.id]; cur != nil {
		e = cur
	}
	if e.row == nil {
		return nil // deleted on the way, e.g. by a cascade
	}
	row := e.row.Clone()
	for name, v := range set {
		if inc, ok := v.(ablage.Incr); ok {
			a, b := row[name].(int64), int64(inc)
			sum := a + b
			if (b > 0 && sum < a) || (b < 0 && sum > a) {
				return fmt.Errorf("cosmosstore: %s.%s overflows an int64", t.Name, name)
			}
			row[name] = sum
		} else {
			row[name] = ablage.CloneValue(v)
		}
	}
	if err := x.claim(ctx, t, e.row, row); err != nil {
		return err
	}
	if err := x.checkRefs(ctx, t, e.row, row); err != nil {
		return err
	}
	x.put(&entry{id: e.id, table: t.Name, row: row, onServer: e.onServer, etag: e.etag})
	return nil
}

// claim moves the unique values of a row from old to row (either may be
// nil): it releases the guards of values the row no longer holds and
// claims the new ones, failing with ErrDuplicate if one is taken.
func (x *txn) claim(ctx context.Context, t ablage.Table, old, row ablage.Row) error {
	for _, fields := range uniqueIndexes(t) {
		var og, ng string
		if old != nil {
			og = guardID(t, fields, old)
		}
		if row != nil {
			ng = guardID(t, fields, row)
		}
		if og == ng {
			continue
		}
		if og != "" {
			// Releasing needs no read: the guard is ours.
			g := x.overlay[og]
			if g == nil {
				g = &entry{id: og, onServer: true}
			}
			x.put(&entry{id: og, onServer: g.onServer, etag: g.etag})
		}
		if ng != "" {
			g := &entry{id: ng}
			if !x.blind {
				var err error
				if g, err = x.loadGuard(ctx, ng); err != nil {
					return err
				}
			}
			if g.exists() {
				return fmt.Errorf("%w: %s %v", ablage.ErrDuplicate, t.Name, fields)
			}
			x.put(&entry{id: ng, owner: row["id"].(string), tb: t.Name, ix: joinFields(fields), onServer: g.onServer, etag: g.etag})
		}
	}
	return nil
}

// checkRefs checks that the references row sets (or changes from old)
// point to existing rows, and touches them in the commit batch (see
// touch) unless the store was opened WithoutReferenceTouches.
func (x *txn) checkRefs(ctx context.Context, t ablage.Table, old, row ablage.Row) error {
	for _, f := range t.Fields {
		if f.Ref == "" {
			continue
		}
		id, ok := row[f.Name].(string)
		if !ok || (old != nil && old[f.Name] == id) {
			continue
		}
		if f.Ref == t.Name && id == row["id"] {
			continue // a row referencing itself
		}
		rt, err := x.sh.table(f.Ref)
		if err != nil {
			return err
		}
		missing := fmt.Errorf("%w: %s.%s points to the missing %s %q", ablage.ErrReference, t.Name, f.Name, f.Ref, id)
		docID := rowDocID(rt.Name, id)
		if !x.blind {
			e, err := x.load(ctx, rt, docID)
			if err != nil {
				return err
			}
			if e.row == nil {
				return missing
			}
		}
		if x.blind || !x.sh.looseRefs {
			x.touches = append(x.touches, touch{docID, missing})
		}
	}
	return nil
}

// delete removes rows and applies the OnDelete rules of the fields
// referencing them, a level of references at a time. Restrict fails only
// if a referencing row remains after the whole delete, as in SQL.
func (x *txn) delete(ctx context.Context, t ablage.Table, list []*entry) error {
	type item struct {
		t ablage.Table
		e *entry
	}
	queue := make([]item, len(list))
	for i, e := range list {
		queue[i] = item{t, e}
	}
	deleted := map[string][]string{} // table -> ids
	tables := map[string]ablage.Table{}
	for len(queue) > 0 {
		level := queue
		queue = nil
		ids := map[string][]string{}
		for _, it := range level {
			e := it.e
			if cur := x.overlay[e.id]; cur != nil {
				e = cur
			}
			if e.row == nil {
				continue // removed by a cascade already
			}
			if err := x.claim(ctx, it.t, e.row, nil); err != nil {
				return err
			}
			x.put(&entry{id: e.id, table: it.t.Name, onServer: e.onServer, etag: e.etag})
			id := e.row["id"].(string)
			ids[it.t.Name] = append(ids[it.t.Name], id)
			deleted[it.t.Name] = append(deleted[it.t.Name], id)
			tables[it.t.Name] = it.t
		}
		for _, name := range sortedKeys(ids) {
			for _, ref := range x.sh.referencing(name) {
				if ref.Field.OnDelete == ablage.Restrict {
					continue
				}
				rt, rows, err := x.referencingRows(ctx, ref, ids[name])
				if err != nil {
					return err
				}
				for _, r := range rows {
					if ref.Field.OnDelete == ablage.Cascade {
						queue = append(queue, item{rt, r})
					} else if err := x.update(ctx, rt, r, ablage.Row{ref.Field.Name: nil}); err != nil {
						return err
					}
				}
			}
		}
	}
	for _, name := range sortedKeys(deleted) {
		for _, ref := range x.sh.referencing(name) {
			if ref.Field.OnDelete != ablage.Restrict {
				continue
			}
			_, rows, err := x.referencingRows(ctx, ref, deleted[name])
			if err != nil {
				return err
			}
			if len(rows) > 0 {
				return fmt.Errorf("%w: %s %q is still referenced by %s.%s", ablage.ErrReference, name, rows[0].row[ref.Field.Name], ref.Table, ref.Field.Name)
			}
		}
	}
	return nil
}

func (x *txn) referencingRows(ctx context.Context, ref ablage.RefField, ids []string) (ablage.Table, []*entry, error) {
	rt, err := x.sh.table(ref.Table)
	if err != nil {
		return rt, nil, err
	}
	where, err := rt.CheckCond(ablage.In(ref.Field.Name, ids...))
	if err != nil {
		return rt, nil, err
	}
	rows, err := x.find(ctx, rt, ablage.Query{Where: where, OrderBy: []ablage.Order{ablage.Asc("id")}})
	return rt, rows, err
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// Cosmos DB takes at most 100 operations and 2 MB per transactional batch.
const (
	maxBatchOps   = 100
	maxBatchBytes = 1800 << 10
)

type batchOp struct {
	phase   int // reads, deletes, replaces, creates
	kind    int
	id      string
	body    []byte
	etag    azcore.ETag
	missing error // the error if the document does not exist (reads)
}

const (
	opTouch = iota
	opDelete
	opReplace
	opCreate
	opUpsert
)

// commit writes the buffered documents: deletes first (so released unique
// values can be claimed again), then replaces, then creates.
func (x *txn) commit(ctx context.Context) error {
	var ops []batchOp
	touched := map[string]bool{}
	for _, tc := range x.touches {
		// A row this transaction writes is checked by its own ETag.
		if x.overlay[tc.id] != nil || touched[tc.id] {
			continue
		}
		touched[tc.id] = true
		ops = append(ops, batchOp{phase: 0, kind: opTouch, id: tc.id, missing: tc.err})
	}
	seen := map[string]bool{}
	for _, id := range x.order {
		e := x.overlay[id]
		if e == nil || seen[id] {
			continue
		}
		seen[id] = true
		switch {
		case !e.exists() && e.onServer:
			ops = append(ops, batchOp{phase: 1, kind: opDelete, id: id, etag: e.etag})
		case e.exists():
			var d doc
			if e.guard() {
				d = doc{ID: id, PK: x.sh.pkValue, T: guardType, R: e.owner, TB: e.tb, IX: e.ix}
			} else {
				t, err := x.sh.table(e.table)
				if err != nil {
					return err
				}
				d = rowDoc(t, x.sh.pkValue, e.row)
			}
			body, err := json.Marshal(d)
			if err != nil {
				return err
			}
			if e.onServer {
				ops = append(ops, batchOp{phase: 2, kind: opReplace, id: id, body: body, etag: e.etag})
			} else {
				ops = append(ops, batchOp{phase: 3, kind: opCreate, id: id, body: body})
			}
		}
	}
	slices.SortStableFunc(ops, func(a, b batchOp) int { return a.phase - b.phase })
	if len(ops) == 0 {
		return nil
	}
	size := 0
	for _, op := range ops {
		size += len(op.body) + 100
	}
	if len(ops) > maxBatchOps || size > maxBatchBytes {
		return fmt.Errorf("%w: %d documents, %d KB (Cosmos DB takes at most %d documents and 2 MB in one transaction)",
			ablage.ErrTooLarge, len(ops), size>>10, maxBatchOps)
	}
	return x.execute(ctx, ops)
}

func (x *txn) execute(ctx context.Context, ops []batchOp) error {
	b := x.sh.c.NewTransactionalBatch(x.sh.pk)
	for _, op := range ops {
		var o *azcosmos.TransactionalBatchItemOptions
		if op.etag != "" {
			etag := op.etag
			o = &azcosmos.TransactionalBatchItemOptions{IfMatchETag: &etag}
		}
		switch op.kind {
		case opTouch:
			var p azcosmos.PatchOperations
			p.AppendIncrement("/rv", 1)
			b.PatchItem(op.id, p, nil)
		case opUpsert:
			b.UpsertItem(op.body, nil)
		case opDelete:
			b.DeleteItem(op.id, o)
		case opReplace:
			b.ReplaceItem(op.id, op.body, o)
		case opCreate:
			b.CreateItem(op.body, nil)
		}
	}
	x.sh.stats.batches.Add(1)
	x.sh.stats.batchOps.Add(int64(len(ops)))
	r, err := x.sh.c.ExecuteTransactionalBatch(ctx, b, nil)
	if err != nil {
		return fmt.Errorf("cosmosstore: batch: %w", err)
	}
	for _, res := range r.OperationResults {
		x.sh.stats.addCharge(res.RequestCharge)
	}
	if r.Success {
		return nil
	}
	for i, res := range r.OperationResults {
		switch res.StatusCode {
		case http.StatusFailedDependency:
			continue
		case http.StatusConflict:
			return fmt.Errorf("%w: %s", ablage.ErrDuplicate, describe(ops[i].id))
		case http.StatusNotFound:
			if ops[i].missing != nil {
				return ops[i].missing
			}
			return fmt.Errorf("%w: %s was deleted concurrently", ablage.ErrStale, ops[i].id)
		case http.StatusPreconditionFailed:
			return fmt.Errorf("%w: %s was changed concurrently", ablage.ErrStale, ops[i].id)
		default:
			return fmt.Errorf("cosmosstore: batch operation on %s failed with status %d", ops[i].id, res.StatusCode)
		}
	}
	return errors.New("cosmosstore: batch failed")
}

// describe names the row or unique value of a document id for errors.
func describe(id string) string {
	if strings.HasPrefix(id, guardType+"|") {
		return "a unique value in " + strings.Split(id, "|")[1] + " is taken"
	}
	table, rid, _ := strings.Cut(id, "|")
	return fmt.Sprintf("%s id %q is taken", table, rid)
}

func joinFields(fields []string) string {
	b, _ := json.Marshal(fields)
	return string(b)
}
