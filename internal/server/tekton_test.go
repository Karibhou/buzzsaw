package server

import (
	"context"
	"strings"
	"testing"

	"github.com/hivecommons/buzzsaw/internal/app"
	"github.com/hivecommons/buzzsaw/internal/diagnose"
)

// TestLiveBackendTektonPRSourceConfigError pins that serve's backend
// selection reaches the adapters: a tekton backend with a forgejo PR source
// and no API root fails on the forge configuration, not on a GitHub token,
// because the request carried serve's backend flags into internal/app.
func TestLiveBackendTektonPRSourceConfigError(t *testing.T) {
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GH_CONFIG_DIR", t.TempDir())
	t.Setenv("BUZZSAW_FORGE_URL", "")
	b := LiveBackend(app.Source{Backend: "tekton", PRSource: "forgejo", NoCache: true})
	_, err := b.Diagnose(context.Background(), app.Source{Repo: "o/r"}, diagnose.Options{})
	if err == nil || !strings.Contains(err.Error(), "API base URL") {
		t.Fatalf("err = %v, want the missing forge API base URL", err)
	}
}
