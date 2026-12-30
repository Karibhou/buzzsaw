package main

import (
	"strings"
	"testing"

	"github.com/hivecommons/buzzsaw/internal/mergeq/forges"
)

// TestPRSourceFlagHelpListsRegistrySources pins that the --pr-source help
// derives from the forge registry: it lists exactly the PR sources the
// tekton backend honors, with the default's token note on github, and never
// a forge without a PR source adapter.
func TestPRSourceFlagHelpListsRegistrySources(t *testing.T) {
	const want = "forge that serves PR state for the tekton adapter: github (default, needs GH_TOKEN), forgejo, gitea"
	if got := prSourceFlagHelp(); got != want {
		t.Errorf("prSourceFlagHelp() = %q, want %q", got, want)
	}
	for _, n := range forges.Names() {
		if n == forges.GitHub || forges.Supports(n, forges.CapPRSource) {
			continue
		}
		if strings.Contains(prSourceFlagHelp(), n) {
			t.Errorf("prSourceFlagHelp() must not list %s, which has no PR source adapter", n)
		}
	}
}

// TestQueueUsageForgeSynopsisDerivesFromRegistry pins that the queue usage
// synopsis lists exactly the forges the merge queue accepts, read from the
// forge registry rather than a hand-maintained list.
func TestQueueUsageForgeSynopsisDerivesFromRegistry(t *testing.T) {
	want := "(-forge " + strings.Join(forges.Names(), "|") + ", temp branches)"
	if !strings.Contains(queueUsage, want) {
		t.Errorf("queueUsage must derive the -forge synopsis from the registry, want %q in:\n%s", want, queueUsage)
	}
}
