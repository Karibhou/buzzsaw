package app

import (
	"slices"
	"testing"

	"github.com/hivecommons/buzzsaw/internal/ghactions"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forges"
)

// TestPRSourceMatchesForgeRegistry pins that validation and construction
// both follow the forge registry: a forge is a PR source exactly when the
// registry says so, and each one it lists has an adapter here.
func TestPRSourceMatchesForgeRegistry(t *testing.T) {
	t.Setenv("GH_TOKEN", "test-token")
	listed := forges.Supporting(forges.CapPRSource)
	for _, name := range forges.Names() {
		want := slices.Contains(listed, name)
		s := Source{Repo: "o/r", Backend: "tekton", PRSource: name, ForgeURL: "https://host/api/v1"}
		if err := s.ValidateBackend(); (err == nil) != want {
			t.Errorf("ValidateBackend with PR source %s: %v, want supported %v", name, err, want)
		}
		if _, err := s.prSource(ghactions.NopCache{}); (err == nil) != want {
			t.Errorf("building PR source %s: %v, want supported %v", name, err, want)
		}
	}
}
