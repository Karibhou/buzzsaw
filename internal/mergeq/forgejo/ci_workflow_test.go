package forgejo_test

import (
	"os"
	"strings"
	"testing"
)

// TestForgeLiveWorkflowRetriesImagePull keeps the ci workflow's forge-live job
// pulling the host image with a bounded retry before starting it. A bare
// docker run turns one registry timeout into a red main.
func TestForgeLiveWorkflowRetriesImagePull(t *testing.T) {
	workflow, err := os.ReadFile("../../../.github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	text := string(workflow)
	checks := []struct{ want, msg string }{
		{"for attempt in 1 2 3 4 5; do\n            docker pull ${{ matrix.image }} && break\n", "ci.yml forge-live no longer pulls the image in a bounded retry loop"},
		{"sleep $((attempt * 10))", "ci.yml forge-live image pull retry has no backoff"},
		{"after $attempt attempts\" >&2\n              exit 1\n", "ci.yml forge-live does not fail the job when every image pull attempt fails"},
	}
	for _, c := range checks {
		if !strings.Contains(text, c.want) {
			t.Error(c.msg)
		}
	}
	if strings.Index(text, "docker pull ${{ matrix.image }}") > strings.Index(text, "docker run -d --name forge") {
		t.Error("ci.yml forge-live pulls the image only after docker run")
	}
}
