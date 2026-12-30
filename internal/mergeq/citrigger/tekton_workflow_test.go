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
