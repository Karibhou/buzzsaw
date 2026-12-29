package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// kubeconfigBody is a minimal kubeconfig NewAdapter can resolve.
const kubeconfigBody = `current-context: work
contexts:
  - name: work
    context: {cluster: prod, user: bot, namespace: tekton}
clusters:
  - name: prod
    cluster: {server: "https://ci.example:6443"}
users:
  - name: bot
    user: {token: sekrit}
`

// TestNewAdapterBackend table-tests backend selection: the default and the
// explicit GitHub Actions path, the Tekton path with its kubeconfig, and
// the error for anything else.
func TestNewAdapterBackend(t *testing.T) {
	t.Setenv("GH_TOKEN", "gh-token")
	kc := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(kc, []byte(kubeconfigBody), 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name    string
		backend string
		want    string
		wantErr string
	}{
		{"default", "", "github-actions", ""},
		{"github-actions", "github-actions", "github-actions", ""},
		{"tekton", "tekton", "tekton", ""},
		{"unknown", "jenkins", "", "unsupported backend"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := Source{Repo: "o/r", Backend: tt.backend, Kubeconfig: kc, NoCache: true}
			ad, err := s.NewAdapter()
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if ad.Name() != tt.want || ad.Repo() != "o/r" {
				t.Fatalf("adapter %s on %q, want %s", ad.Name(), ad.Repo(), tt.want)
			}
		})
	}
}

// TestNewAdapterTektonKubeconfigError pins that a broken kubeconfig path
// surfaces at construction, before any run is fetched.
func TestNewAdapterTektonKubeconfigError(t *testing.T) {
	t.Setenv("GH_TOKEN", "gh-token")
	s := Source{Repo: "o/r", Backend: "tekton", Kubeconfig: "/nonexistent/kubeconfig", NoCache: true}
	_, err := s.NewAdapter()
	if err == nil || !strings.Contains(err.Error(), "kubeconfig") {
		t.Fatalf("err = %v, want a kubeconfig error", err)
	}
}
