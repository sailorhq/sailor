package reconcile_test

import (
	"os/exec"
	"strings"
	"testing"
)

// banned packages are everything that can WRITE to a target or decide to
// re-publish. internal/reconcile must never import any of them -- not as a
// matter of code review discipline, but as a build-time fact this test
// checks on every run. See the package doc's three enforcement points.
var banned = []string{
	"github.com/sailorhq/sailor/internal/publish",
	"github.com/sailorhq/sailor/internal/api",
	"github.com/sailorhq/sailor/cmd/sailor/handlers",
}

// TestImportBan asserts internal/reconcile's own dependency graph never
// reaches a package that can write to a publish target. A future change
// that made the reconciler import internal/publish -- say, to "helpfully"
// trigger a re-publish on drift -- would be a decision 10 violation, and
// this test fails the moment that import is added, not whenever someone
// happens to notice in review.
func TestImportBan(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", "github.com/sailorhq/sailor/internal/reconcile").CombinedOutput()
	if err != nil {
		t.Fatalf("go list -deps failed: %v\n%s", err, out)
	}

	deps := strings.Split(strings.TrimSpace(string(out)), "\n")
	depSet := make(map[string]bool, len(deps))
	for _, d := range deps {
		depSet[d] = true
	}

	for _, pkg := range banned {
		if depSet[pkg] {
			t.Errorf("internal/reconcile must never depend on %s -- it is a write path, "+
				"and the reconciler is detect-and-report only (decision 10)", pkg)
		}
	}
}
