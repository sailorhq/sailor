package pgstore_test

import (
	"testing"

	"github.com/sailorhq/sailor/internal/store"
	"github.com/sailorhq/sailor/internal/store/pgstore"
	"github.com/sailorhq/sailor/internal/store/pgtest"
	"github.com/sailorhq/sailor/internal/store/storetest"
)

// TestPgStore_SatisfiesStoreContract runs the SAME suite memstore passes,
// assertion for assertion.
//
// That is the whole correctness claim for this package, and it is also what
// licenses the in-memory store to stand in for Postgres everywhere else: the
// fake is trustworthy precisely because both implementations answer to one
// contract. A divergence is a bug in whichever one differs from it, never a
// reason to soften the suite.
func TestPgStore_SatisfiesStoreContract(t *testing.T) {
	storetest.Run(t, "pgstore", func(t *testing.T) store.Store {
		s := pgstore.New(pgtest.NewPool(t))
		t.Cleanup(func() { _ = s.Close() })
		return s
	})
}
