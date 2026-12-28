package server

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

// TestDeployManifestsPinOneImage guards the image pins under deploy/. The
// ci deploy-manifest job resolves only the serve manifest's pin, so another
// manifest left behind on an older image goes unchecked, and an image older
// than a command or flag in its args crash-loops the pod.
func TestDeployManifestsPinOneImage(t *testing.T) {
	const servePath = "../../deploy/buzzsaw-serve.yaml"
	imageLine := regexp.MustCompile(`(?m)^\s*image:\s*ghcr\.io/hivecommons/buzzsaw:(\S+)`)
	pin := func(path string) []string {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var tags []string
		for _, m := range imageLine.FindAllStringSubmatch(string(b), -1) {
			tags = append(tags, m[1])
		}
		return tags
	}
	// Images with a known defect that a rollback or an older release tag
	// would otherwise bring back.
	const partialReads = "its queue reads only the first page of a commit's checks and can land a red batch"
	const loopExits = "its supervised loop exits on an idle repository or a failed round, so BuzzsawLoopStale cannot fire"
	knownBad := map[string]string{
		"sha-105b2f2": partialReads,
		"v0.3.0":      partialReads,
		"v0.4.0":      partialReads,
		"v0.5.0":      partialReads,
		"v0.5.1":      loopExits,
		"sha-9c5e8c0": loopExits,
	}
	serve := pin(servePath)
	if len(serve) != 1 {
		t.Fatalf("%s pins %d buzzsaw images, want 1", servePath, len(serve))
	}
	if why, ok := knownBad[serve[0]]; ok {
		t.Errorf("%s pins %s: %s", servePath, serve[0], why)
	}
	paths, err := filepath.Glob("../../deploy/*.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		for _, tag := range pin(path) {
			if tag != serve[0] {
				t.Errorf("%s pins %s, but %s pins %s: keep every manifest on one image", path, tag, servePath, serve[0])
			}
		}
	}
}
