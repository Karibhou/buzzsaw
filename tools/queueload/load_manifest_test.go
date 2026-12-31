package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// loadManifestFiles are the checked-in load-test manifests and the helper
// that renders them. Every third-party image they run must be pinned by
// digest: the tier is applied by hand into a throwaway namespace rather
// than by CI, but docs/results.md sends a developer at these files to
// reproduce the load results, so a mutable tag lets whoever can move it
// change what that namespace runs with no reviewed diff (issue #582).
// The weekly pin-check workflow re-resolves the pins; this test keeps a
// new or edited manifest from reintroducing a bare tag in between.
var loadManifestFiles = []string{
	"queueload.yaml",
	"queueload-pg.yaml",
	"queueload-realci.yaml",
	"forgejo-tune.yaml",
	"forgejo-tune-runners.yaml",
	"forgejo-tune.sh",
}

// imageRefPattern matches an image reference in a manifest: an `image:`
// line in the YAML files, or the FJIMAGE default in forgejo-tune.sh, whose
// value feeds the __FJIMAGE__ placeholder of forgejo-tune.yaml.
var imageRefPattern = regexp.MustCompile(`(?m)^\s*image:\s*(\S+)|FJIMAGE="\$\{FJIMAGE:-([^"]+)\}"`)

// digestSuffix reports whether a reference is pinned to exact bytes.
var digestSuffix = regexp.MustCompile(`@sha256:[0-9a-f]{64}$`)

// TestLoadManifestsPinImagesByDigest fails when any image a load-test
// manifest runs is referenced by mutable tag. The __FJIMAGE__ placeholder
// is the one exemption: it is replaced by the FJIMAGE default of
// forgejo-tune.sh, which the same loop checks is itself pinned.
func TestLoadManifestsPinImagesByDigest(t *testing.T) {
	dir := "../../test/load"
	unpinned := 0
	for _, name := range loadManifestFiles {
		text, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		refs := 0
		for _, m := range imageRefPattern.FindAllStringSubmatch(string(text), -1) {
			ref := m[1]
			if ref == "" {
				ref = m[2]
			}
			if ref == "__FJIMAGE__" {
				continue
			}
			refs++
			if !digestSuffix.MatchString(ref) {
				t.Errorf("%s runs %s by mutable tag; pin it by digest like the workflow images", name, ref)
				unpinned++
			}
		}
		if refs == 0 {
			t.Errorf("%s lists no image; the manifest moved or the file list is stale", name)
		}
	}
	if unpinned == 0 && testing.Verbose() {
		t.Log("every load-test image reference is digest-pinned (measured)")
	}
}

// TestLoadManifestsRunSupportedLines keeps the load-test tier off upstream
// release lines that no longer receive security fixes, the staleness a
// matching digest cannot reveal: alpine 3.20 left support in April 2026
// and Forgejo stopped patching the 11 line, so the manifests run alpine
// 3.25, Forgejo 15 (the LTS line the live conformance tier tests) and
// runner 13 (issue #582). The weekly checkforgeversions run watches the
// live tier's lines; this keeps the load tier's from silently regressing.
func TestLoadManifestsRunSupportedLines(t *testing.T) {
	dir := "../../test/load"
	supported := []struct{ file, line, want string }{
		{"queueload.yaml", "forgejo 15", "codeberg.org/forgejo/forgejo:15@sha256:"},
		{"queueload-pg.yaml", "forgejo 15", "codeberg.org/forgejo/forgejo:15@sha256:"},
		{"forgejo-tune.sh", "forgejo 15", "codeberg.org/forgejo/forgejo:15@sha256:"},
		{"queueload-realci.yaml", "runner 13", "data.forgejo.org/forgejo/runner:13@sha256:"},
		{"forgejo-tune-runners.yaml", "runner 13", "data.forgejo.org/forgejo/runner:13@sha256:"},
		{"queueload.yaml", "alpine 3.25", "alpine:3.25@"},
		{"queueload-pg.yaml", "alpine 3.25", "alpine:3.25@"},
		{"forgejo-tune.yaml", "alpine 3.25", "alpine:3.25@"},
	}
	for _, s := range supported {
		text, err := os.ReadFile(filepath.Join(dir, s.file))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(text), s.want) {
			t.Errorf("%s no longer runs the supported line %s", s.file, s.line)
		}
	}
	for _, stale := range []string{"alpine:3.20", "forgejo:11", "runner:11"} {
		for _, name := range loadManifestFiles {
			text, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(text), stale) {
				t.Errorf("%s still references the unmaintained line %s", name, stale)
			}
		}
	}
}
