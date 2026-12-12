package memstore_test

import (
	"testing"

	"github.com/sailorhq/sailor/internal/store"
	"github.com/sailorhq/sailor/internal/store/memstore"
	"github.com/sailorhq/sailor/internal/store/storetest"
)

// TestMemStore_SatisfiesStoreContract is what licenses the in-memory store to
// stand in for Postgres across the rest of the suite. It is not a smoke test:
// it is the SAME contract the production store must pass, assertion for
// assertion.
func TestMemStore_SatisfiesStoreContract(t *testing.T) {
	storetest.Run(t, "memstore", func(t *testing.T) store.Store {
		s := memstore.New()
		t.Cleanup(func() { _ = s.Close() })
		return s
	})
}
