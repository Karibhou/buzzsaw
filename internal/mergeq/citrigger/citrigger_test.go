package citrigger_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/hivecommons/buzzsaw/internal/mergeq/citrigger"
)

func TestWebhookSignsAndPostsTarget(t *testing.T) {
	secret := []byte("s3cret")
	var got citrigger.Target
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		m := hmac.New(sha256.New, secret)
		m.Write(b)
		if r.Header.Get("X-Buzzsaw-Signature-256") != "sha256="+hex.EncodeToString(m.Sum(nil)) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.Unmarshal(b, &got)
	}))
	defer srv.Close()
	err := citrigger.Webhook{URL: srv.URL, Secret: secret}.Trigger(context.Background(), citrigger.Target{Ref: "r", SHA: "abc", PRs: []int{7}})
	if err != nil || got.SHA != "abc" || got.PRs[0] != 7 {
		t.Fatalf("err=%v got=%+v", err, got)
	}
	if err := (citrigger.Webhook{URL: srv.URL, Secret: []byte("wrong")}).Trigger(context.Background(), citrigger.Target{}); err == nil {
		t.Fatal("a rejected webhook must surface as an error")
	}
}

func TestGitHubActionsDispatchesWorkflow(t *testing.T) {
	var path, auth string
	var body struct {
		Ref    string            `json:"ref"`
		Inputs map[string]string `json:"inputs"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, auth = r.URL.Path, r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	g := citrigger.GitHubActions{Owner: "o", Repo: "r", Workflow: "ci.yml", Token: "tok", BaseURL: srv.URL}
	if err := g.Trigger(context.Background(), citrigger.Target{Ref: "buzzsaw/queue/t1", SHA: "abc", Base: "main", PRs: []int{1, 2}}); err != nil {
		t.Fatal(err)
	}
	if path != "/repos/o/r/actions/workflows/ci.yml/dispatches" || auth != "Bearer tok" ||
		body.Ref != "buzzsaw/queue/t1" || body.Inputs["sha"] != "abc" || body.Inputs["prs"] != "[1,2]" {
		t.Fatalf("path=%s auth=%s body=%+v", path, auth, body)
	}
	if err := (citrigger.GitHubActions{}).Trigger(context.Background(), citrigger.Target{}); err == nil {
		t.Fatal("missing config must error")
	}
}

func TestGitHubActionsSurfacesHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) }))
	defer srv.Close()
	g := citrigger.GitHubActions{Owner: "o", Repo: "r", Workflow: "ci.yml", BaseURL: srv.URL}
	if err := g.Trigger(context.Background(), citrigger.Target{}); err == nil {
		t.Fatal("404 must surface as an error")
	}
}

func TestTriggerImplementations(t *testing.T) {
	var _ citrigger.Trigger = citrigger.Noop{}
	var _ citrigger.Trigger = citrigger.Webhook{}
	var _ citrigger.Trigger = citrigger.GitHubActions{}
	if err := (citrigger.Tekton{}).Trigger(context.Background(), citrigger.Target{}); !errors.Is(err, citrigger.ErrNotImplemented) {
		t.Fatalf("Tekton stub must report ErrNotImplemented, got %v", err)
	}
}
