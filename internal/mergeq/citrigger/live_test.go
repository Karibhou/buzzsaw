package citrigger_test

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq/citrigger"
)

// Live tier: drives a real Tekton Triggers EventListener. Skipped unless
// BUZZSAW_LIVE_TEKTON_URL (the EventListener address), BUZZSAW_LIVE_TEKTON_SECRET
// and BUZZSAW_LIVE_TEKTON_NAMESPACE are set and kubectl can reach the cluster.
// The workflow live.yml creates a kind cluster, installs Tekton Pipelines and
// Triggers, applies the recipe from docs/ci-triggers.md and exports these.
const (
	tektonURLEnv    = "BUZZSAW_LIVE_TEKTON_URL"
	tektonSecretEnv = "BUZZSAW_LIVE_TEKTON_SECRET"
	tektonNSEnv     = "BUZZSAW_LIVE_TEKTON_NAMESPACE"
	tektonRunWait   = "180s"
	kubectlTimeout  = 4 * time.Minute
)

func kubectl(t *testing.T, ns string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), kubectlTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "kubectl", append([]string{"-n", ns}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("kubectl %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestLiveTektonEventListenerStartsRun(t *testing.T) {
	url, secret, ns := os.Getenv(tektonURLEnv), os.Getenv(tektonSecretEnv), os.Getenv(tektonNSEnv)
	if url == "" || secret == "" || ns == "" {
		t.Skipf("set %s, %s and %s to run against a live Tekton Triggers cluster", tektonURLEnv, tektonSecretEnv, tektonNSEnv)
	}
	ctx := context.Background()
	target := citrigger.Target{Ref: "buzzsaw/queue/live", SHA: "0123456789abcdef0123456789abcdef01234567", Base: "main", PRs: []int{7, 8}}

	// A wrong secret must be rejected by the github interceptor: no run starts.
	bad := citrigger.Tekton{URL: url, Repo: "o/r", Secret: []byte("wrong-" + secret)}
	if err := bad.Trigger(ctx, target); err == nil {
		t.Log("listener accepted a wrong secret; checking that no run was created for it")
	}
	if n := kubectl(t, ns, "get", "taskruns", "-o", "name"); n != "" {
		t.Fatalf("a run exists after a badly signed event: %s", n)
	}

	good := citrigger.Tekton{URL: url, Repo: "o/r", Secret: []byte(secret)}
	if err := good.Trigger(ctx, target); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(kubectlTimeout)
	var name string
	for name == "" {
		name = kubectl(t, ns, "get", "taskruns", "-o", "name")
		if name == "" && time.Now().After(deadline) {
			t.Fatal("no TaskRun created by the EventListener")
		}
		if name == "" {
			time.Sleep(time.Second)
		}
	}
	params := kubectl(t, ns, "get", name, "-o", "jsonpath={.spec.params[*].value}")
	for _, want := range []string{target.SHA, target.Ref, "main", "7,8", "o/r"} {
		if !strings.Contains(params, want) {
			t.Fatalf("TaskRun params %q lack %q", params, want)
		}
	}
	kubectl(t, ns, "wait", "--for=condition=Succeeded", name, "--timeout="+tektonRunWait)
	t.Logf("EventListener started %s with the queue params and it succeeded (measured)", name)
}
