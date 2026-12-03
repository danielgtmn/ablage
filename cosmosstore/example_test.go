package cosmosstore_test

import (
	"context"
	"log"
	"os"

	"github.com/Azure/azure-sdk-for-go/sdk/data/azcosmos"
	"github.com/ownlabs-dev/ablage"
	"github.com/ownlabs-dev/ablage/cosmosstore"
)

type customer struct {
	ID       string
	Version  int64 `db:",version"`
	TenantID string
	Email    string
}

// A repository on Cosmos DB, one store per tenant.
func Example() {
	ctx := context.Background()
	cred, err := azcosmos.NewKeyCredential(os.Getenv("COSMOS_KEY"))
	if err != nil {
		log.Fatal(err)
	}
	client, err := azcosmos.NewClientWithKey(os.Getenv("COSMOS_ENDPOINT"), cred, nil)
	if err != nil {
		log.Fatal(err)
	}
	db, err := client.NewDatabase("app")
	if err != nil {
		log.Fatal(err)
	}

	// Per tenant: a store in the tenant's partition of the container.
	container, err := db.NewContainer("rows")
	if err != nil {
		log.Fatal(err)
	}
	store, err := cosmosstore.New(container, "acme")
	if err != nil {
		log.Fatal(err)
	}
	repo, err := ablage.NewRepository[customer](store, "customers", ablage.WithUniqueIndex("email"))
	if err != nil {
		log.Fatal(err)
	}

	// On deploy: the container, with the indexing policy of every table
	// stored in it (cosmosstore.UpdateIndexingPolicy when they change).
	if _, err := cosmosstore.CreateContainer(ctx, db, "rows", 0, repo.Table()); err != nil {
		log.Fatal(err)
	}

	if err := store.Migrate(ctx); err != nil {
		log.Fatal(err)
	}
	c := customer{TenantID: "acme", Email: "ada@example.org"}
	if err := repo.Create(ctx, &c); err != nil {
		log.Fatal(err)
	}
}
