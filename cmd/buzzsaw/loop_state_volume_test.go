package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/hivecommons/buzzsaw/internal/diskcache"
	"gopkg.in/yaml.v3"
)

// minLoopStateHeadroomBytes is the floor deploy/buzzsaw-loop.yaml must leave
// on the state claim over the event log and disk cache bounds. The guard
// state file itself is kilobytes, but its save writes path+".tmp" and the
// cache writes w-* temporaries alongside the entries it counts, and a claim
// with no bytes left turns the state save into the write that fails with
// ENOSPC, restarting the loop with the round it just applied unrecorded.
const minLoopStateHeadroomBytes int64 = 128 << 20

// loopManifestEnv is one container env entry of the loop Deployment.
type loopManifestEnv struct {
	Name  string `yaml:"name"`
	Value string `yaml:"value"`
}

// loopManifestMount is one container volume mount of the loop Deployment.
type loopManifestMount struct {
	Name      string `yaml:"name"`
	MountPath string `yaml:"mountPath"`
}

// loopManifestContainer is the buzzsaw container of the loop Deployment.
type loopManifestContainer struct {
	Name         string              `yaml:"name"`
	Args         []string            `yaml:"args"`
	Env          []loopManifestEnv   `yaml:"env"`
	VolumeMounts []loopManifestMount `yaml:"volumeMounts"`
}

// loopManifestVolume is one pod volume of the loop Deployment.
type loopManifestVolume struct {
	Name                  string `yaml:"name"`
	PersistentVolumeClaim struct {
		ClaimName string `yaml:"claimName"`
	} `yaml:"persistentVolumeClaim"`
}

// loopManifestDoc is one document of deploy/buzzsaw-loop.yaml, decoded far
// enough to read the state claim's size and the Deployment's container.
type loopManifestDoc struct {
	Kind     string `yaml:"kind"`
	Metadata struct {
		Name string `yaml:"name"`
	} `yaml:"metadata"`
	Spec struct {
		Resources struct {
			Requests struct {
				Storage string `yaml:"storage"`
			} `yaml:"requests"`
		} `yaml:"resources"`
		Template struct {
			Spec struct {
				Containers []loopManifestContainer `yaml:"containers"`
				Volumes    []loopManifestVolume    `yaml:"volumes"`
			} `yaml:"spec"`
		} `yaml:"template"`
	} `yaml:"spec"`
}

// decodeLoopManifest decodes every YAML document of the loop manifest, so a
// test can pick the claim and the Deployment out by kind instead of by
// position.
func decodeLoopManifest(t *testing.T, path string) []loopManifestDoc {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var docs []loopManifestDoc
	in := yaml.NewDecoder(bytes.NewReader(raw))
	for {
		var doc loopManifestDoc
		if err := in.Decode(&doc); err != nil {
			if !errors.Is(err, io.EOF) {
				t.Fatalf("parse %s: %v", path, err)
			}
			return docs
		}
		docs = append(docs, doc)
	}
}

// TestLoopStateClaimCoversEveryTenant guards the sizing of the
// buzzsaw-loop-state claim. Three tenants share it: the guard state file
// (kilobytes), the event log, bounded by rotation at
// defaultEventsRotateBytes with defaultEventsRotateKeep old files kept, and
// the disk cache --cache-dir enables, bounded by BUZZSAW_DIR_CACHE_BYTES.
// The cache's byte budget counts only its own 32-hex .json entries and the
// event log's rotation cannot see the cache, so neither bound knows about
// the other: with the 512 MiB process default the two bounds sum to the
// whole 2 Gi claim, and the manifest must pin the cache below the leftover
// (or drop it with --no-cache) for the claim to keep headroom.
func TestLoopStateClaimCoversEveryTenant(t *testing.T) {
	const manifest = "../../deploy/buzzsaw-loop.yaml"
	var pvc, dep *loopManifestDoc
	for _, doc := range decodeLoopManifest(t, manifest) {
		switch doc.Kind {
		case "PersistentVolumeClaim":
			pvc = &doc
		case "Deployment":
			dep = &doc
		}
	}
	if pvc == nil {
		t.Fatalf("%s has no PersistentVolumeClaim document", manifest)
	}
	if dep == nil {
		t.Fatalf("%s has no Deployment document", manifest)
	}
	pod := dep.Spec.Template.Spec
	var c *loopManifestContainer
	for i := range pod.Containers {
		if pod.Containers[i].Name == "buzzsaw" {
			c = &pod.Containers[i]
		}
	}
	if c == nil {
		t.Fatalf("%s: no buzzsaw container", manifest)
	}

	// The claim's mount path, from the volume whose PVC reference names the
	// claim document, so the budgets below only count a path that actually
	// sits on the claim.
	mountPath := ""
	for _, v := range pod.Volumes {
		if v.PersistentVolumeClaim.ClaimName != pvc.Metadata.Name {
			continue
		}
		for _, m := range c.VolumeMounts {
			if m.Name == v.Name {
				mountPath = m.MountPath
			}
		}
	}
	if mountPath == "" {
		t.Fatalf("%s: the %s claim is not mounted by the buzzsaw container", manifest, pvc.Metadata.Name)
	}
	onClaim := func(p string) bool {
		return p == mountPath || strings.HasPrefix(p, mountPath+"/")
	}
	argValue := func(flag string) (string, bool) {
		for i, a := range c.Args {
			if a == flag && i+1 < len(c.Args) {
				return c.Args[i+1], true
			}
		}
		return "", false
	}
	hasFlag := func(flag string) bool {
		for _, a := range c.Args {
			if a == flag {
				return true
			}
		}
		return false
	}

	claim, err := parseQuantityBytes(pvc.Spec.Resources.Requests.Storage)
	if err != nil {
		t.Fatalf("%s: %v", manifest, err)
	}

	// The event log bound: the loop opens --events with the default
	// rotation (cmd/buzzsaw/watch.go), so its cap on the claim is the
	// current file plus the kept rotations.
	eventsBound := int64(0)
	if eventsPath, ok := argValue("--events"); ok && onClaim(eventsPath) {
		eventsBound = defaultEventsRotateBytes * int64(defaultEventsRotateKeep+1)
	}

	// The cache bound: the cache the loop wires unless --no-cache, at the
	// budget the manifest pins. An unset knob runs the process default and
	// an unparseable one falls back to it with a WARN, so both resolve here
	// the way the loop would see them.
	cacheBound := int64(0)
	if !hasFlag("--no-cache") {
		if cacheDir, ok := argValue("--cache-dir"); ok && onClaim(cacheDir) {
			// The test process must not leak its own BUZZSAW_DIR_CACHE_BYTES
			// into the default the manifest would fall back to.
			t.Setenv(diskcache.DirCacheBytesEnv, "")
			cacheBound = diskcache.DirCacheBytes()
			for _, e := range c.Env {
				if e.Name != diskcache.DirCacheBytesEnv {
					continue
				}
				n, err := strconv.ParseInt(e.Value, 10, 64)
				if err != nil || n <= 0 {
					t.Errorf("%s sets %s=%q, which the knob cannot parse (a plain byte count, not a size string): the loop keeps the %d default", manifest, diskcache.DirCacheBytesEnv, e.Value, diskcache.DirCacheBytes())
					continue
				}
				cacheBound = n
			}
		}
	}

	if headroom := claim - eventsBound - cacheBound; headroom < minLoopStateHeadroomBytes {
		t.Errorf("%s: the %s claim (%d bytes) minus the event log bound (%d bytes) minus the disk cache bound (%d bytes) leaves %d bytes, want at least %d: with no headroom the write that fails with ENOSPC is the guard state save",
			manifest, pvc.Metadata.Name, claim, eventsBound, cacheBound, headroom, minLoopStateHeadroomBytes)
	}
}

// parseQuantityBytes reads the byte count of a Kubernetes storage quantity
// as the deploy manifests write it: a plain byte count or a binary-SI
// suffix (Ki, Mi, Gi, Ti). Anything else is a sizing this guard cannot
// check, so it is rejected rather than guessed at.
func parseQuantityBytes(q string) (int64, error) {
	for _, s := range []struct {
		suffix string
		mult   int64
	}{
		{"Ki", 1 << 10},
		{"Mi", 1 << 20},
		{"Gi", 1 << 30},
		{"Ti", 1 << 40},
	} {
		if strings.HasSuffix(q, s.suffix) {
			n, err := strconv.ParseInt(strings.TrimSuffix(q, s.suffix), 10, 64)
			if err != nil {
				return 0, fmt.Errorf("quantity %q: %v", q, err)
			}
			return n * s.mult, nil
		}
	}
	n, err := strconv.ParseInt(q, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("quantity %q: %v", q, err)
	}
	return n, nil
}

func TestParseQuantityBytes(t *testing.T) {
	cases := []struct {
		name    string
		q       string
		want    int64
		wantErr bool
	}{
		{name: "plain byte count", q: "1024", want: 1024},
		{name: "kibi", q: "1Ki", want: 1 << 10},
		{name: "mebi", q: "512Mi", want: 512 << 20},
		{name: "gibi", q: "2Gi", want: 2 << 30},
		{name: "tebi", q: "1Ti", want: 1 << 40},
		{name: "empty", q: "", wantErr: true},
		{name: "decimal suffix", q: "2G", wantErr: true},
		{name: "fractional", q: "1.5Gi", wantErr: true},
		{name: "suffix alone", q: "Gi", wantErr: true},
		{name: "not a number", q: "abc", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseQuantityBytes(tc.q)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("parseQuantityBytes(%q) accepted a quantity the manifests never write", tc.q)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseQuantityBytes(%q): %v", tc.q, err)
			}
			if got != tc.want {
				t.Errorf("parseQuantityBytes(%q) = %d, want %d", tc.q, got, tc.want)
			}
		})
	}
}
