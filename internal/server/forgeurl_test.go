package server

import (
	"context"
	"github.com/hivecommons/buzzsaw/internal/app"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// TestLiveUnstickLoopUseForgeURL checks that serve's --api-url reaches the
// unstick and loop adapters instead of defaulting to github.com.
func TestLiveUnstickLoopUseForgeURL(t *testing.T) {
	t.Setenv("GH_TOKEN", "test-token")
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.NotFound(w, r)
	}))
	defer srv.Close()
	b := LiveBackend(appSourceWithURL(srv.URL))
	q := UnstickQuery{Repo: "o/r", Base: "main"}
	for name, run := range map[string]func() error{
		"unstick": func() error { _, err := b.Unstick(context.Background(), q); return err },
		"loop":    func() error { _, err := b.Loop(context.Background(), q); return err },
	} {
		hits.Store(0)
		_ = run()
		if hits.Load() == 0 {
			t.Errorf("%s never called the configured API root", name)
		}
	}
}

func appSourceWithURL(u string) app.Source {
	return app.Source{ForgeURL: u, CacheDir: "", NoCache: true}
}
