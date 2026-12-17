package forges_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq/forges"
)

// Real-host smoke tier. Read-only: it lists queued PRs and refs against a live
// host and mutates nothing (DryRun refuses any non-GET request). Skipped unless
// BUZZSAW_SMOKE_FORGE and BUZZSAW_SMOKE_REPO are set. Optional:
// BUZZSAW_SMOKE_URL (self-hosted API base), BUZZSAW_SMOKE_BASE (default main),
// and the forge's token variable (GITHUB_TOKEN, FORGEJO_TOKEN, GITEA_TOKEN, GITLAB_TOKEN).
const (
	smokeForgeEnv = "BUZZSAW_SMOKE_FORGE"
	smokeRepoEnv  = "BUZZSAW_SMOKE_REPO"
	smokeURLEnv   = "BUZZSAW_SMOKE_URL"
	smokeBaseEnv  = "BUZZSAW_SMOKE_BASE"
	smokeTimeout  = 30 * time.Second
	smokeBase     = "main"
)

func TestSmokeReadOnlyAgainstRealHost(t *testing.T) {
	name, repo := os.Getenv(smokeForgeEnv), os.Getenv(smokeRepoEnv)
	if name == "" || repo == "" {
		t.Skipf("set %s and %s to run the real-host smoke tier", smokeForgeEnv, smokeRepoEnv)
	}
	base := os.Getenv(smokeBaseEnv)
	if base == "" {
		base = smokeBase
	}
	f, err := forges.Open(forges.Options{
		Forge:  name,
		Repo:   repo,
		APIURL: os.Getenv(smokeURLEnv),
		Token:  os.Getenv(forges.DefaultTokenEnv(name)),
		DryRun: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), smokeTimeout)
	defer cancel()
	prs, err := f.ListQueued(ctx, base)
	if err != nil {
		t.Fatalf("ListQueued on %s %s: %v", name, repo, err)
	}
	for _, p := range prs {
		if p.Number == 0 || p.HeadSHA == "" {
			t.Errorf("malformed PR from %s: %+v", name, p)
		}
	}
	t.Logf("%s %s: %d queued PRs on %s", name, repo, len(prs), base)
}
