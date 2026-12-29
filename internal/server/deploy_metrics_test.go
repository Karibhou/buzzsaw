package server

import (
	"bytes"
	"errors"
	"io"
	"os"
	"strconv"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestDeployManifestsMetricsScrapeDiscovery guards the scrape discovery for
// the /metrics endpoint of every shipped pod template: serve registers
// /metrics on its API port, the queue and the loop on their -metrics-addr
// listeners, and the alert rules in deploy/buzzsaw-alerts.yaml evaluate
// series from all three. Each pod template must carry the standard
// prometheus.io annotations, with the scrape port pinned to the manifest's
// own named container port so the two cannot drift. Without them a
// collector has no shipped way to find the endpoint, and the alert rules
// have nothing to evaluate.
func TestDeployManifestsMetricsScrapeDiscovery(t *testing.T) {
	for _, tc := range []struct {
		manifest string
		portName string
	}{
		{"../../deploy/buzzsaw-serve.yaml", "http"},
		{"../../deploy/buzzsaw-queue.yaml", "metrics"},
		{"../../deploy/buzzsaw-loop.yaml", "metrics"},
	} {
		b, err := os.ReadFile(tc.manifest)
		if err != nil {
			t.Fatal(err)
		}
		// The manifests are multi-document (the PVCs come first); pick the
		// Deployment by kind rather than by position.
		type manifestDoc struct {
			Kind string `yaml:"kind"`
			Spec struct {
				Template struct {
					Metadata struct {
						Annotations map[string]string `yaml:"annotations"`
					} `yaml:"metadata"`
					Spec struct {
						Containers []struct {
							Ports []struct {
								Name          string `yaml:"name"`
								ContainerPort int    `yaml:"containerPort"`
							} `yaml:"ports"`
						} `yaml:"containers"`
					} `yaml:"spec"`
				} `yaml:"template"`
			} `yaml:"spec"`
		}
		var doc manifestDoc
		found := false
		dec := yaml.NewDecoder(bytes.NewReader(b))
		for {
			var d manifestDoc
			if err := dec.Decode(&d); err != nil {
				if errors.Is(err, io.EOF) {
					break
				}
				t.Fatalf("parse %s: %v", tc.manifest, err)
			}
			if d.Kind == "Deployment" {
				doc, found = d, true
				break
			}
		}
		if !found {
			t.Fatalf("%s has no Deployment document", tc.manifest)
		}
		ann := doc.Spec.Template.Metadata.Annotations
		if len(ann) == 0 {
			t.Errorf("%s: pod template carries no annotations: /metrics has no scrape discovery", tc.manifest)
			continue
		}
		var scrapePort int
		for _, c := range doc.Spec.Template.Spec.Containers {
			for _, p := range c.Ports {
				if p.Name == tc.portName {
					scrapePort = p.ContainerPort
				}
			}
		}
		if scrapePort == 0 {
			t.Fatalf("%s: no container port named %q to pin the scrape port to", tc.manifest, tc.portName)
		}
		for _, a := range []struct {
			key  string
			want string
		}{
			{"prometheus.io/scrape", "true"},
			{"prometheus.io/port", strconv.Itoa(scrapePort)},
			{"prometheus.io/path", "/metrics"},
		} {
			if got := ann[a.key]; got != a.want {
				t.Errorf("%s: pod annotation %s = %q, want %q: without it annotation-based collectors cannot find /metrics", tc.manifest, a.key, got, a.want)
			}
		}
	}
}
