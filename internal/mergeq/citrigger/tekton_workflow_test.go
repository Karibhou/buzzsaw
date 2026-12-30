package citrigger_test

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// TestTektonLiveWorkflowVerifiesManifestDigests keeps the live workflow's
// tekton-live job installing Tekton from pinned manifests whose sha256 is
// checked before anything reaches the cluster. The upstream bucket serves
// its latest/ paths from whichever release is newest and publishes no
// checksum sidecar next to the manifests, so the old step applied whatever
// the bucket happened to serve, unverified, and two runs a week apart
// could install different software (issue #477).
func TestTektonLiveWorkflowVerifiesManifestDigests(t *testing.T) {
	workflow, err := os.ReadFile("../../../.github/workflows/live.yml")
	if err != nil {
		t.Fatal(err)
	}
	text := string(workflow)
	for _, mutable := range []string{
		"tekton-releases/pipeline/latest",
		"tekton-releases/triggers/latest",
	} {
		if strings.Contains(text, mutable) {
			t.Errorf("live.yml installs Tekton from the mutable URL %s", mutable)
		}
	}
	if strings.Contains(text, "kubectl apply -f https://") {
		t.Error("live.yml applies a manifest straight from a network URL")
	}
	curl := regexp.MustCompile(`(?m)^\s*curl -fsS -o (\S+) (\S+)$`)
	verify := regexp.MustCompile(`(?m)^\s*echo "([0-9a-f]{64})  (\S+)" \| sha256sum -c$`)
	digests := map[string]string{}
	for _, m := range verify.FindAllStringSubmatch(text, -1) {
		digests[m[2]] = m[1]
	}
	for _, m := range curl.FindAllStringSubmatch(text, -1) {
		file, url := m[1], m[2]
		if !strings.Contains(url, "/previous/") {
			t.Errorf("%s is downloaded from %s, not a pinned previous/ path", file, url)
		}
		digest, ok := digests[file]
		if !ok {
			t.Errorf("%s is downloaded but no sha256sum -c line verifies it", file)
			continue
		}
		apply := strings.Index(text, "kubectl apply -f "+file)
		if apply < 0 {
			t.Errorf("%s is downloaded and verified but never applied", file)
			continue
		}
		if strings.Index(text, digest) > apply {
			t.Errorf("%s is applied before its digest is verified", file)
		}
	}
}

// TestTektonLiveWorkflowRetriesEventListenerDeploymentWait keeps the live
// workflow's tekton-live job waiting on the el-buzzsaw-queue Deployment
// through the window in which the Tekton Triggers controller has not yet
// created it. The Deployment is not in test/live/tekton.yaml: the
// EventListener's controller creates it while reconciling, and kubectl wait
// errors at once with NotFound when the object is missing, so a single wait
// right after kubectl apply spends none of its budget on the creation
// window and the job fails spuriously whenever the apply lands inside the
// controller's warm-up, before the Go test even starts (issue #555).
func TestTektonLiveWorkflowRetriesEventListenerDeploymentWait(t *testing.T) {
	workflow, err := os.ReadFile("../../../.github/workflows/live.yml")
	if err != nil {
		t.Fatal(err)
	}
	text := string(workflow)
	apply := strings.Index(text, "kubectl apply -f test/live/tekton.yaml")
	if apply < 0 {
		t.Fatal("live.yml no longer applies test/live/tekton.yaml")
	}
	rest := text[apply:]
	wait := regexp.MustCompile(`kubectl wait --for=condition=Available deployment/el-buzzsaw-queue`)
	waits := wait.FindAllStringIndex(rest, -1)
	if len(waits) < 2 {
		t.Errorf("live.yml waits on deployment/el-buzzsaw-queue %d time(s) after the apply; the controller-created Deployment needs a retried wait plus a final probe so its creation window cannot fail the job", len(waits))
		return
	}
	last := waits[len(waits)-1][0]
	if strings.LastIndex(rest[:last], "for i in $(seq 1") < 0 {
		t.Error("live.yml's last wait on deployment/el-buzzsaw-queue is not preceded by a retry loop")
	}
}
