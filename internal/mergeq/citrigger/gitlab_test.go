package citrigger_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/hivecommons/buzzsaw/internal/mergeq/citrigger"
)

func TestGitLabCreatesPipelineOnTempRef(t *testing.T) {
	var path, token string
	var got struct {
		Ref       string `json:"ref"`
		Variables []struct{ Key, Value string }
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, token = r.URL.EscapedPath(), r.Header.Get("PRIVATE-TOKEN")
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()
	g := citrigger.GitLab{Project: "grp/proj", Token: "tok", BaseURL: srv.URL + "/api/v4"}
	target := citrigger.Target{Ref: "buzzsaw/queue/t1", SHA: "abc", Base: "main", PRs: []int{1, 2}}
	if err := g.Trigger(context.Background(), target); err != nil {
		t.Fatal(err)
	}
	if path != "/api/v4/projects/grp%2Fproj/pipeline" || token != "tok" || got.Ref != "buzzsaw/queue/t1" {
		t.Fatalf("path=%s token=%s body=%+v", path, token, got)
	}
	vars := map[string]string{}
	for _, v := range got.Variables {
		vars[v.Key] = v.Value
	}
	if vars["BUZZSAW_SHA"] != "abc" || vars["BUZZSAW_PRS"] != "1,2" || vars["BUZZSAW_BASE"] != "main" {
		t.Fatalf("variables = %v", vars)
	}
}

func TestGitLabTriggerRejectsMissingProject(t *testing.T) {
	if err := (citrigger.GitLab{}).Trigger(context.Background(), citrigger.Target{}); err == nil {
		t.Fatal("want an error without a project")
	}
}
