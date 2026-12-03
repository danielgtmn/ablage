package cosmosstore_test

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/data/azcosmos"
	"github.com/ownlabs-dev/ablage"
	"github.com/ownlabs-dev/ablage/cosmosstore"
	"github.com/ownlabs-dev/ablage/storetest"
)

// EmulatorEnv names the variable holding the endpoint of a Cosmos DB
// (emulator), e.g. http://localhost:8081/. Without it the tests skip.
// ABLAGE_TEST_COSMOS_KEY overrides the emulator's well-known key.
const EmulatorEnv = "ABLAGE_TEST_COSMOS"

const emulatorKey = "C2y6yDjf5/R+ob0N8A7Cgv30VRDJIWEHLM+4QDU5DE2nQ9nDuVTqobD4b8mGGyPMbIZnqyMsEcaGQy67XIw/Jw=="

var (
	once      sync.Once
	container *azcosmos.ContainerClient
	setupErr  error
	cleanup   func()
)

func TestMain(m *testing.M) {
	code := m.Run()
	if cleanup != nil {
		cleanup()
	}
	os.Exit(code)
}

// open returns an empty store in a new partition of the test container.
func open(t *testing.T) *cosmosstore.Store {
	t.Helper()
	endpoint := os.Getenv(EmulatorEnv)
	if endpoint == "" {
		t.Skipf("set %s to run the Cosmos DB tests", EmulatorEnv)
	}
	once.Do(func() {
		key := os.Getenv("ABLAGE_TEST_COSMOS_KEY")
		if key == "" {
			key = emulatorKey
		}
		cred, err := azcosmos.NewKeyCredential(key)
		if err != nil {
			setupErr = err
			return
		}
		client, err := azcosmos.NewClientWithKey(endpoint, cred, nil)
		if err != nil {
			setupErr = err
			return
		}
		ctx := context.Background()
		name := "ablage_test_" + rand.Text()[:8]
		if _, err := client.CreateDatabase(ctx, azcosmos.DatabaseProperties{ID: name}, nil); err != nil {
			setupErr = err
			return
		}
		db, _ := client.NewDatabase(name)
		cleanup = func() { db.Delete(context.Background(), nil) }
		container, setupErr = cosmosstore.CreateContainer(ctx, db, "rows", 0)
	})
	if setupErr != nil {
		t.Fatal(setupErr)
	}
	s, err := cosmosstore.New(container, "test-"+rand.Text())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestConformance(t *testing.T) {
	storetest.Run(t, func(t *testing.T) ablage.Store { return open(t) })
}

var ctx = context.Background()

var items = ablage.Table{Name: "items", Fields: []ablage.Field{
	{Name: "name", Type: ablage.String},
	{Name: "code", Type: ablage.String, Nullable: true, Unique: true},
	{Name: "n", Type: ablage.Int},
}}

// The requests common operations need: the cost of an app on Cosmos DB.
func TestRequests(t *testing.T) {
	s := open(t)
	must(t, s.Declare(items))
	must(t, s.Migrate(ctx))
	cases := []struct {
		name string
		fn   func() error
		want cosmosstore.Stats
	}{
		{"insert without unique value", func() error {
			return s.Insert(ctx, "items", ablage.Row{"id": "a", "name": "A"})
		}, cosmosstore.Stats{Batches: 1, BatchOps: 1}},
		{"insert with unique value", func() error {
			return s.Insert(ctx, "items", ablage.Row{"id": "b", "name": "B", "code": "x"})
		}, cosmosstore.Stats{Batches: 1, BatchOps: 2}},
		{"find by id", func() error {
			_, err := s.Find(ctx, "items", ablage.Query{Where: ablage.Eq("id", "a")})
			return err
		}, cosmosstore.Stats{PointReads: 1}},
		{"find by id in a scope", func() error {
			_, err := s.Find(ctx, "items", ablage.Query{Where: ablage.And(ablage.Eq("name", "A"), ablage.Eq("id", "a"))})
			return err
		}, cosmosstore.Stats{PointReads: 1}},
		{"update by id", func() error {
			_, err := s.Update(ctx, "items", ablage.Row{"n": ablage.Incr(1)}, ablage.Eq("id", "a"))
			return err
		}, cosmosstore.Stats{PointReads: 1, Batches: 1, BatchOps: 1}},
		{"change a unique value", func() error {
			_, err := s.Update(ctx, "items", ablage.Row{"code": "y"}, ablage.Eq("id", "b"))
			return err
		}, cosmosstore.Stats{PointReads: 2, Batches: 1, BatchOps: 3}},
		{"upsert on a unique value", func() error {
			_, err := s.UpsertOn(ctx, "items", []string{"code"}, ablage.Row{"id": "c", "name": "C", "code": "y"}, ablage.Row{"n": ablage.Incr(1)}, ablage.All)
			return err
		}, cosmosstore.Stats{PointReads: 2, Batches: 1, BatchOps: 1}},
		{"count", func() error {
			_, err := s.Count(ctx, "items", ablage.Gt("n", 0))
			return err
		}, cosmosstore.Stats{Queries: 1}},
		{"query", func() error {
			_, err := s.Find(ctx, "items", ablage.Query{Where: ablage.Prefix("name", "A"), Limit: 10})
			return err
		}, cosmosstore.Stats{Queries: 1, QueryItems: 1}},
		{"delete by id", func() error {
			_, err := s.Delete(ctx, "items", ablage.Eq("id", "b"))
			return err
		}, cosmosstore.Stats{PointReads: 1, Batches: 1, BatchOps: 2}},
	}
	for _, tc := range cases {
		before := s.Stats()
		must(t, tc.fn())
		got := s.Stats()
		got = cosmosstore.Stats{
			PointReads: got.PointReads - before.PointReads, Queries: got.Queries - before.Queries,
			QueryItems: got.QueryItems - before.QueryItems, Batches: got.Batches - before.Batches, BatchOps: got.BatchOps - before.BatchOps,
		}
		if got != tc.want {
			t.Errorf("%s: %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

// Fields and unique indexes added later reach rows written before.
func TestMigrateAddsToExistingRows(t *testing.T) {
	s := open(t)
	must(t, s.Declare(items))
	must(t, s.Migrate(ctx))
	must(t, s.Insert(ctx, "items", ablage.Row{"id": "a", "name": "A"}))
	must(t, s.Insert(ctx, "items", ablage.Row{"id": "b", "name": "B"}))

	later := items
	later.Fields = append(append([]ablage.Field(nil), items.Fields...),
		ablage.Field{Name: "rank", Type: ablage.Int},
		ablage.Field{Name: "note", Type: ablage.String, Nullable: true},
	)
	later.Indexes = []ablage.Index{{Fields: []string{"name"}, Unique: true}}
	// A new store on the same partition, as after a deploy.
	s2, err := cosmosstore.New(containerOf(t), partitionOf(s))
	must(t, err)
	must(t, s2.Declare(later))
	must(t, s2.Migrate(ctx))
	n, err := s2.Count(ctx, "items", ablage.Eq("rank", 0))
	must(t, err)
	if n != 2 {
		t.Errorf("rows with the new field's zero value: %d, want 2", n)
	}
	n, err = s2.Count(ctx, "items", ablage.Null("note"))
	must(t, err)
	if n != 2 {
		t.Errorf("rows with the new nullable field NULL: %d, want 2", n)
	}
	if err := s2.Insert(ctx, "items", ablage.Row{"id": "c", "name": "A"}); err == nil {
		t.Error("the new unique index does not cover rows written before")
	}
	// Dropping the index again frees the values.
	s3, err := cosmosstore.New(containerOf(t), partitionOf(s))
	must(t, err)
	later.Indexes = nil
	must(t, s3.Declare(later))
	must(t, s3.Migrate(ctx))
	must(t, s3.Insert(ctx, "items", ablage.Row{"id": "c", "name": "A"}))
}

func containerOf(*testing.T) *azcosmos.ContainerClient { return container }

func partitionOf(s *cosmosstore.Store) string { return s.Partition() }

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// Concurrent increments outside Tx are retried on ETag conflicts; none is
// lost.
func TestConcurrentIncrements(t *testing.T) {
	s := open(t)
	must(t, s.Declare(items))
	must(t, s.Migrate(ctx))
	must(t, s.Insert(ctx, "items", ablage.Row{"id": "a", "name": "A"}))
	s2, err := cosmosstore.New(containerOf(t), partitionOf(s), cosmosstore.WithRetries(50))
	must(t, err)
	must(t, s2.Declare(items))
	must(t, s2.Migrate(ctx))
	var wg sync.WaitGroup
	errs := make(chan error, 40)
	for range 8 {
		wg.Go(func() {
			for range 5 {
				if _, err := s2.Update(ctx, "items", ablage.Row{"n": ablage.Incr(1)}, ablage.Eq("id", "a")); err != nil {
					errs <- err
				}
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	rows, err := s.Find(ctx, "items", ablage.Query{Where: ablage.Eq("id", "a")})
	must(t, err)
	if rows[0]["n"] != int64(40) {
		t.Errorf("n = %v after 40 increments", rows[0]["n"])
	}
}

// A transaction whose row was changed after it read it fails with
// ErrStale and writes nothing.
func TestTxStale(t *testing.T) {
	s := open(t)
	must(t, s.Declare(items))
	must(t, s.Migrate(ctx))
	must(t, s.Insert(ctx, "items", ablage.Row{"id": "a", "name": "A"}))
	err := s.Tx(ctx, func(tx ablage.Store) error {
		if _, err := tx.Update(ctx, "items", ablage.Row{"name": "from tx"}, ablage.Eq("id", "a")); err != nil {
			return err
		}
		if err := tx.Insert(ctx, "items", ablage.Row{"id": "b", "name": "B", "code": "x"}); err != nil {
			return err
		}
		// Someone else changes the row before the commit.
		_, err := s.Update(ctx, "items", ablage.Row{"name": "concurrent"}, ablage.Eq("id", "a"))
		return err
	})
	if !errors.Is(err, ablage.ErrStale) {
		t.Fatalf("Tx: %v, want ErrStale", err)
	}
	rows, err := s.Find(ctx, "items", ablage.Query{})
	must(t, err)
	if len(rows) != 1 || rows[0]["name"] != "concurrent" {
		t.Errorf("after the failed Tx: %v", rows)
	}
	// The unique value the failed Tx claimed is free.
	must(t, s.Insert(ctx, "items", ablage.Row{"id": "c", "name": "C", "code": "x"}))
}

// Two stores inserting the same unique value at once: exactly one wins.
func TestConcurrentUnique(t *testing.T) {
	s := open(t)
	must(t, s.Declare(items))
	must(t, s.Migrate(ctx))
	var wg sync.WaitGroup
	results := make([]error, 10)
	for i := range results {
		wg.Go(func() {
			results[i] = s.Insert(ctx, "items", ablage.Row{"id": fmt.Sprint("r", i), "name": "x", "code": "same"})
		})
	}
	wg.Wait()
	won := 0
	for _, err := range results {
		switch {
		case err == nil:
			won++
		case !errors.Is(err, ablage.ErrDuplicate):
			t.Errorf("unexpected error: %v", err)
		}
	}
	n, err := s.Count(ctx, "items", ablage.Eq("code", "same"))
	must(t, err)
	if won != 1 || n != 1 {
		t.Errorf("%d inserts succeeded, %d rows hold the value; want 1 and 1", won, n)
	}
}

var (
	parents  = ablage.Table{Name: "parents", Fields: []ablage.Field{{Name: "name", Type: ablage.String}}}
	children = ablage.Table{Name: "children", Fields: []ablage.Field{{Name: "parent", Type: ablage.String, Ref: "parents"}}}
)

// A delete and a write referencing the deleted row at the same time never
// leave a dangling reference: whichever commits second fails.
func TestReferenceRace(t *testing.T) {
	s := open(t)
	must(t, s.Declare(parents, children))
	must(t, s.Migrate(ctx))
	must(t, s.Insert(ctx, "parents", ablage.Row{"id": "p", "name": "P"}))

	// The child's transaction checks the parent, then the parent goes.
	err := s.Tx(ctx, func(tx ablage.Store) error {
		if err := tx.Insert(ctx, "children", ablage.Row{"id": "c1", "parent": "p"}); err != nil {
			return err
		}
		_, err := s.Delete(ctx, "parents", ablage.Eq("id", "p"))
		return err
	})
	if !errors.Is(err, ablage.ErrReference) {
		t.Errorf("insert committed after its parent was deleted: %v, want ErrReference", err)
	}

	// The delete's transaction finds no children, then one is inserted.
	must(t, s.Insert(ctx, "parents", ablage.Row{"id": "q", "name": "Q"}))
	err = s.Tx(ctx, func(tx ablage.Store) error {
		if _, err := tx.Delete(ctx, "parents", ablage.Eq("id", "q")); err != nil {
			return err
		}
		return s.Insert(ctx, "children", ablage.Row{"id": "c2", "parent": "q"})
	})
	if !errors.Is(err, ablage.ErrStale) {
		t.Errorf("delete committed after a child appeared: %v, want ErrStale", err)
	}
	n, err := s.Count(ctx, "parents", ablage.Eq("id", "q"))
	must(t, err)
	if n != 1 {
		t.Error("the referenced parent was deleted")
	}
	// Outside a transaction the delete starts over and sees the child.
	if _, err := s.Delete(ctx, "parents", ablage.Eq("id", "q")); !errors.Is(err, ablage.ErrReference) {
		t.Errorf("delete of a referenced row: %v, want ErrReference", err)
	}
}
