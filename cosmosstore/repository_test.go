package cosmosstore_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ownlabs-dev/ablage"
)

type project struct {
	ID        string
	Version   int64      `db:",version"`
	CreatedAt time.Time  `db:",created"`
	UpdatedAt time.Time  `db:",updated"`
	DeletedAt *time.Time `db:",deleted"`
	TenantID  string     `db:",index"`
	Name      string
	Labels    []string
}

type tenantKey struct{}

// The package example (example_test.go in ablage) on Cosmos DB: the way
// apps use ablage, through a repository with scope, versions, soft delete
// and a unique index.
func TestRepository(t *testing.T) {
	store := open(t)
	ctx := context.WithValue(context.Background(), tenantKey{}, "acme")
	projects, err := ablage.NewRepository[project](store, "projects",
		ablage.WithUniqueIndex("tenant_id", "name"),
		ablage.WithScope(func(ctx context.Context) (ablage.Cond, error) {
			t, _ := ctx.Value(tenantKey{}).(string)
			if t == "" {
				return ablage.All, errors.New("no tenant")
			}
			return ablage.Eq("tenant_id", t), nil
		}),
	)
	must(t, err)
	must(t, store.Migrate(ctx))

	p := project{TenantID: "acme", Name: "Website", Labels: []string{"web"}}
	must(t, projects.Create(ctx, &p))
	dup := project{TenantID: "acme", Name: "Website"}
	if err := projects.Create(ctx, &dup); !errors.Is(err, ablage.ErrDuplicate) {
		t.Errorf("duplicate name: %v", err)
	}
	p, err = projects.Update(ctx, p.ID, func(p *project) error {
		p.Name = "Web site"
		return nil
	})
	must(t, err)
	if p.Name != "Web site" || p.Version != 2 {
		t.Errorf("after update: %+v", p)
	}
	list, err := projects.Find(ctx, ablage.Query{Where: ablage.Prefix("name", "Web")})
	must(t, err)
	if len(list) != 1 || len(list[0].Labels) != 1 || list[0].Labels[0] != "web" {
		t.Errorf("find: %+v", list)
	}
	other := project{TenantID: "globex", Name: "Intranet"}
	if err := projects.Create(ctx, &other); !errors.Is(err, ablage.ErrOutOfScope) {
		t.Errorf("other tenant: %v", err)
	}
	// A stale version is refused.
	stale := p
	_, err = projects.Update(ctx, p.ID, func(p *project) error { p.Name = "x"; return nil })
	must(t, err)
	stale.Name = "lost update"
	if err := projects.Replace(ctx, &stale); !errors.Is(err, ablage.ErrStale) {
		t.Errorf("replace with a stale version: %v", err)
	}
	must(t, projects.Delete(ctx, p.ID))
	n, err := projects.Count(ctx, ablage.All)
	must(t, err)
	if n != 0 {
		t.Errorf("count after delete: %d", n)
	}
	// The name of a soft-deleted project is free again.
	again := project{TenantID: "acme", Name: "x"}
	must(t, projects.Create(ctx, &again))
}

// The requests a repository makes for its everyday operations.
func TestRepositoryRequests(t *testing.T) {
	store := open(t)
	ctx := context.WithValue(context.Background(), tenantKey{}, "acme")
	projects, err := ablage.NewRepository[project](store, "projects",
		ablage.WithUniqueIndex("tenant_id", "name"),
		ablage.WithScope(func(ctx context.Context) (ablage.Cond, error) {
			return ablage.Eq("tenant_id", ctx.Value(tenantKey{}).(string)), nil
		}),
	)
	must(t, err)
	must(t, store.Migrate(ctx))
	p := project{TenantID: "acme", Name: "Website"}
	step := func(name string, fn func() error) {
		t.Helper()
		before := store.Stats()
		must(t, fn())
		after := store.Stats()
		t.Logf("%-28s point reads %d, queries %d (%d docs), batches %d (%d ops)", name,
			after.PointReads-before.PointReads, after.Queries-before.Queries, after.QueryItems-before.QueryItems,
			after.Batches-before.Batches, after.BatchOps-before.BatchOps)
	}
	step("Create", func() error { return projects.Create(ctx, &p) })
	step("Get", func() error { _, err := projects.Get(ctx, p.ID); return err })
	step("Update", func() error {
		_, err := projects.Update(ctx, p.ID, func(p *project) error { p.Name = "Web site"; return nil })
		return err
	})
	step("Patch", func() error { return projects.Patch(ctx, p.ID, ablage.Row{"labels": []string{"a"}}) })
	step("Find (prefix, limit 20)", func() error {
		_, err := projects.Find(ctx, ablage.Query{Where: ablage.Prefix("name", "Web"), Limit: 20})
		return err
	})
	step("Count", func() error { _, err := projects.Count(ctx, ablage.All); return err })
	step("Delete (soft)", func() error { return projects.Delete(ctx, p.ID) })
}
