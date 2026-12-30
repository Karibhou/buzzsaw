package capacity

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/ghrest"
)

func newTestGitHub(t *testing.T, h http.HandlerFunc) *GitHub {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	g := NewGitHub("", "tok", "capacity")
	g.BaseURL = srv.URL + "/"
	g.HTTP = srv.Client()
	return g
}

func newRateLimitedGitHub(t *testing.T, remaining string, status int) *GitHub {
	t.Helper()
	return newTestGitHub(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", remaining)
		w.WriteHeader(status)
	})
}

func TestNewGitHubDefaults(t *testing.T) {
	g := NewGitHub("", "tok", "lbl")
	if g.BaseURL != ghrest.DefaultBaseURL || g.Token != "tok" || g.Label != "lbl" {
		t.Fatalf("unexpected defaults: %+v", g)
	}
	if g := NewGitHub("https://ghe.example.com/api/v3", "tok", "lbl"); g.BaseURL != "https://ghe.example.com/api/v3" {
		t.Fatalf("api root not kept: %+v", g)
	}
}

func TestGitHubFindOpen(t *testing.T) {
	ctx := context.Background()
	page := func(n int, body string, pr bool) map[string]any {
		m := map[string]any{"number": n, "html_url": fmt.Sprintf("https://x/%d", n), "body": body}
		if pr {
			m["pull_request"] = map[string]any{}
		}
		return m
	}
	t.Run("skips pull requests and matches marker", func(t *testing.T) {
		g := newTestGitHub(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != "/repos/o/r/issues" {
				t.Errorf("unexpected request %s %s", r.Method, r.URL)
			}
			q := r.URL.Query()
			if q.Get("state") != "open" || q.Get("labels") != "capacity" || q.Get("page") != "1" {
				t.Errorf("unexpected query %v", q)
			}
			for k, want := range map[string]string{"Authorization": "Bearer tok", "User-Agent": "buzzsaw"} {
				if got := r.Header.Get(k); got != want {
					t.Errorf("header %s = %q, want %q", k, got, want)
				}
			}
			_ = json.NewEncoder(w).Encode([]any{page(1, "MARK", true), page(2, "other", false), page(3, "has MARK inside", false)})
		})
		ref, err := g.FindOpen(ctx, "o/r", "MARK")
		if err != nil || ref == nil || ref.Number != 3 || ref.Repo != "o/r" || ref.URL != "https://x/3" {
			t.Fatalf("ref=%+v err=%v", ref, err)
		}
	})
	t.Run("no match returns nil without error", func(t *testing.T) {
		g := newTestGitHub(t, func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode([]any{page(1, "nope", false)})
		})
		ref, err := g.FindOpen(ctx, "o/r", "MARK")
		if err != nil || ref != nil {
			t.Fatalf("ref=%+v err=%v", ref, err)
		}
	})
	t.Run("pages until a short page and stops at the page cap", func(t *testing.T) {
		pages := 0
		g := newTestGitHub(t, func(w http.ResponseWriter, r *http.Request) {
			pages++
			full := make([]any, findPerPage)
			for i := range full {
				full[i] = page(i+1, "x", false)
			}
			_ = json.NewEncoder(w).Encode(full)
		})
		ref, err := g.FindOpen(ctx, "o/r", "MARK")
		if err != nil || ref != nil || pages != findMaxPages {
			t.Fatalf("ref=%+v err=%v pages=%d", ref, err, pages)
		}
	})
	t.Run("finds the marker on a later page", func(t *testing.T) {
		g := newTestGitHub(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("page") == "1" {
				full := make([]any, findPerPage)
				for i := range full {
					full[i] = page(i+1, "x", false)
				}
				_ = json.NewEncoder(w).Encode(full)
				return
			}
			_ = json.NewEncoder(w).Encode([]any{page(500, "MARK", false)})
		})
		ref, err := g.FindOpen(ctx, "o/r", "MARK")
		if err != nil || ref == nil || ref.Number != 500 {
			t.Fatalf("ref=%+v err=%v", ref, err)
		}
	})
	t.Run("http error is returned", func(t *testing.T) {
		g := newTestGitHub(t, func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		})
		if _, err := g.FindOpen(ctx, "o/r", "MARK"); err == nil || !strings.Contains(err.Error(), "500") {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("invalid json is returned", func(t *testing.T) {
		g := newTestGitHub(t, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("{not json")) })
		if _, err := g.FindOpen(ctx, "o/r", "MARK"); err == nil {
			t.Fatal("want decode error")
		}
	})
}

func TestGitHubCreate(t *testing.T) {
	var got map[string]any
	g := newTestGitHub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/repos/o/r/issues" || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("unexpected request %s %s %v", r.Method, r.URL, r.Header)
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"number":42,"html_url":"https://x/42"}`))
	})
	ref, err := g.Create(context.Background(), "o/r", NewIssue{Title: "t", Body: "b", Labels: []string{"capacity"}, Assignees: []string{"a"}})
	if err != nil || ref.Number != 42 || ref.URL != "https://x/42" || ref.Repo != "o/r" {
		t.Fatalf("ref=%+v err=%v", ref, err)
	}
	if got["title"] != "t" || got["body"] != "b" {
		t.Fatalf("payload=%v", got)
	}
	for key, want := range map[string]string{"labels": "capacity", "assignees": "a"} {
		if l, _ := got[key].([]any); len(l) != 1 || l[0] != want {
			t.Fatalf("%s=%v", key, got[key])
		}
	}
}

func TestGitHubCommentAndClose(t *testing.T) {
	var method, path string
	var body map[string]string
	g := newTestGitHub(t, func(w http.ResponseWriter, r *http.Request) {
		method, path = r.Method, r.URL.Path
		body = nil
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.WriteHeader(http.StatusOK)
	})
	ctx := context.Background()
	if err := g.Comment(ctx, "o/r", 7, "hello"); err != nil {
		t.Fatal(err)
	}
	if method != http.MethodPost || path != "/repos/o/r/issues/7/comments" || body["body"] != "hello" {
		t.Fatalf("comment: %s %s %v", method, path, body)
	}
	if err := g.Close(ctx, "o/r", 7); err != nil {
		t.Fatal(err)
	}
	if method != http.MethodPatch || path != "/repos/o/r/issues/7" || body["state"] != "closed" || body["state_reason"] != "completed" {
		t.Fatalf("close: %s %s %v", method, path, body)
	}
}

func TestGitHubDoErrors(t *testing.T) {
	ctx := context.Background()
	t.Run("error body is truncated", func(t *testing.T) {
		g := newTestGitHub(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(strings.Repeat("e", ghrest.MaxErrBody*3)))
		})
		err := g.Comment(ctx, "o/r", 1, "x")
		if err == nil || !strings.Contains(err.Error(), "422") || len(err.Error()) > ghrest.MaxErrBody+100 {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("spent rate limit fails the tick instead of stalling it", func(t *testing.T) {
		g := newTestGitHub(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10))
			w.WriteHeader(http.StatusTooManyRequests)
		})
		err := g.Close(ctx, "o/r", 1)
		if err == nil || !strings.Contains(err.Error(), "rate limit") {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("low rate limit on success is not an error", func(t *testing.T) {
		g := newRateLimitedGitHub(t, "0", http.StatusOK)
		if err := g.Close(ctx, "o/r", 1); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("transport error is returned", func(t *testing.T) {
		g := newTestGitHub(t, func(w http.ResponseWriter, r *http.Request) {})
		g.BaseURL = "http://127.0.0.1:1/"
		if err := g.Comment(ctx, "o/r", 1, "x"); err == nil {
			t.Fatal("want transport error")
		}
	})
	t.Run("transient 5xx is retried within the tick", func(t *testing.T) {
		calls := 0
		g := newTestGitHub(t, func(w http.ResponseWriter, r *http.Request) {
			calls++
			if calls == 1 {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusOK)
		})
		if err := g.Comment(ctx, "o/r", 1, "x"); err != nil {
			t.Fatalf("err=%v", err)
		}
		if calls != 2 {
			t.Fatalf("calls=%d, want one retry after the 5xx", calls)
		}
	})
}
