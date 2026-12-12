package mongostore_test

import (
	"testing"

	"github.com/sailorhq/sailor/internal/store"
	"github.com/sailorhq/sailor/internal/store/mongostore"
	"github.com/sailorhq/sailor/internal/store/mongotest"
	"github.com/sailorhq/sailor/internal/store/storetest"
)

// TestMongoStore_SatisfiesStoreContract runs the SAME suite memstore and
// pgstore pass, assertion for assertion, completely unmodified.
//
// That is the whole correctness claim for this package: the store.Store/
// store.Tx seam is genuinely backend-agnostic if a THIRD implementation,
// built to a storage model Postgres and bbolt never had to care about, still
// satisfies every behavioral guarantee the other two do. A divergence is a
// bug in this package, never a reason to soften the suite.
func TestMongoStore_SatisfiesStoreContract(t *testing.T) {
	storetest.Run(t, "mongostore", func(t *testing.T) store.Store {
		s := mongostore.New(mongotest.NewDatabase(t))
		t.Cleanup(func() { _ = s.Close() })
		return s
	})
}
