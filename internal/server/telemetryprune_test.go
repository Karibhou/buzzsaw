package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/app"
	"github.com/hivecommons/buzzsaw/internal/diagnose"
	"github.com/hivecommons/buzzsaw/internal/panel"
	"github.com/hivecommons/buzzsaw/internal/testutil"
)

// TestPanelCacheBoundsTelemetryState covers both ways an entry leaves the
// cache: the history store and the write error count of its repo go with it.
func TestPanelCacheBoundsTelemetryState(t *testing.T) {
	const repo = "o/leaves"
	noRefresh := Backend{Panel: func(context.Context, app.Source, diagnose.Options) (panel.Panel, error) {
		return panel.Panel{}, os.ErrNotExist
	}}
	tests := []struct {
		name  string
		leave func(c *panelCache)
	}{
		{"idle sweep", func(c *panelCache) { c.sweep(noRefresh) }},
		{"evicted at the cap", func(c *panelCache) {
			c.mu.Lock()
			defer c.mu.Unlock()
			c.evict()
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("BUZZSAW_CAPACITY_DISABLED", "1")
			t.Setenv(app.HiveURLEnv, "")
			app.PruneTelemetry(nil, 0)
			// A history path that is a file makes every store write fail.
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "history"), []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
			src := app.Source{Repo: repo, CacheDir: dir, Adapter: testutil.Fixture()}
			if _, err := app.Panel(context.Background(), src, time.Now().UTC(), diagnose.Options{}); err != nil {
				t.Fatal(err)
			}
			c := &panelCache{ctx: context.Background(), interval: time.Hour, max: 1, entries: map[string]*panelEntry{
				"k": {src: src, lastReq: time.Now().Add(-2 * panelIdleTTL)},
			}}
			metrics := func() string {
				var sb strings.Builder
				c.writeHealth(&sb)
				return sb.String()
			}
			if body := metrics(); !strings.Contains(body, "buzzsaw_history_stores 1\n") {
				t.Fatalf("store gauge missing before the entry leaves:\n%s", body)
			}
			if app.HistoryWriteErrors()[repo] == 0 {
				t.Fatal("setup recorded no history write error")
			}
			tt.leave(c)
			if body := metrics(); !strings.Contains(body, "buzzsaw_history_stores 0\n") {
				t.Errorf("history store outlived its panel entry:\n%s", body)
			}
			if n, ok := app.HistoryWriteErrors()[repo]; ok {
				t.Errorf("history error count outlived its panel entry: %d", n)
			}
		})
	}
}
