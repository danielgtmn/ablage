package storetest_test

import (
	"testing"

	"github.com/ownlabs-dev/ablage/internal/testdb"
	"github.com/ownlabs-dev/ablage/storetest"
)

func TestStores(t *testing.T) {
	for _, b := range testdb.All() {
		t.Run(b.Name, func(t *testing.T) { storetest.Run(t, storetest.Opener(b.Open)) })
	}
}
