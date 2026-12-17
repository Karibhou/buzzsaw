package citrigger_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq/citrigger"
)

const (
	secret = "s3cret-value"
	token  = "tok-value"
)

// received is one request seen by the fake CI endpoint.
type received struct {
	r    *http.Request
	body []byte
}

// ciEndpoint records requests and answers with a settable status.
type ciEndpoint struct {
	srv    *httptest.Server
	mu     sync.Mutex
	status int
	got    []received
}

func newEndpoint(t *testing.T) *ciEndpoint {
	e := &ciEndpoint{status: http.StatusOK}
	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		e.mu.Lock()
		e.got = append(e.got, received{r: r, body: b})
		st := e.status
		e.mu.Unlock()
		w.WriteHeader(st)
		_, _ = w.Write([]byte("body mentions " + secret + " and " + token))
	}))
	t.Cleanup(e.srv.Close)
	return e
}

func (e *ciEndpoint) setStatus(s int) { e.mu.Lock(); e.status = s; e.mu.Unlock() }
func (e *ciEndpoint) requests() []received {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]received(nil), e.got...)
}

// impl describes one trigger under test: how to build it against an endpoint
// and how to read the build request back as a Target.
type impl struct {
	name    string
	build   func(url string) citrigger.Trigger
	decode  func(t *testing.T, rc received) citrigger.Target
	signed  func(rc received) bool // nil when the trigger has no signing
	hasAuth func(rc received) bool // nil when the trigger sends no credentials
}

func hmacOK(rc received, header string) bool {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write(rc.body)
	return rc.r.Header.Get(header) == "sha256="+hex.EncodeToString(m.Sum(nil))
}

func decodeJSON(t *testing.T, rc received) citrigger.Target {
	var tg citrigger.Target
	if err := json.Unmarshal(rc.body, &tg); err != nil {
		t.Fatalf("body is not JSON: %v", err)
	}
	return tg
}

func impls() []impl {
	return []impl{
		{name: "webhook",
			build:  func(u string) citrigger.Trigger { return citrigger.Webhook{URL: u, Secret: []byte(secret)} },
			decode: decodeJSON,
			signed: func(rc received) bool { return hmacOK(rc, "X-Buzzsaw-Signature-256") }},
		{name: "tekton",
			build: func(u string) citrigger.Trigger {
				return citrigger.Tekton{URL: u, Repo: "o/r", Secret: []byte(secret), Token: token}
			},
			decode: func(t *testing.T, rc received) citrigger.Target {
				tg := decodeJSON(t, rc)
				var extra struct {
					CSV  string `json:"prs_csv"`
					Repo string `json:"repo"`
				}
				_ = json.Unmarshal(rc.body, &extra)
				want := make([]string, len(tg.PRs))
				for i, n := range tg.PRs {
					want[i] = fmt.Sprint(n)
				}
				if extra.CSV != strings.Join(want, ",") || extra.Repo != "o/r" {
					t.Fatalf("tekton binding fields wrong: %s", rc.body)
				}
				return tg
			},
			signed: func(rc received) bool {
				return hmacOK(rc, "X-Hub-Signature-256") && hmacOK(rc, "X-Buzzsaw-Signature-256")
			},
			hasAuth: func(rc received) bool { return rc.r.Header.Get("Authorization") == "Bearer "+token }},
		{name: "github-actions",
			build: func(u string) citrigger.Trigger {
				return citrigger.GitHubActions{Owner: "o", Repo: "r", Workflow: "ci.yml", Token: token, BaseURL: u}
			},
			decode: func(t *testing.T, rc received) citrigger.Target {
				var b struct {
					Ref    string            `json:"ref"`
					Inputs map[string]string `json:"inputs"`
				}
				if err := json.Unmarshal(rc.body, &b); err != nil {
					t.Fatal(err)
				}
				if rc.r.URL.Path != "/repos/o/r/actions/workflows/ci.yml/dispatches" {
					t.Fatalf("path %s", rc.r.URL.Path)
				}
				var prs []int
				_ = json.Unmarshal([]byte(b.Inputs["prs"]), &prs)
				return citrigger.Target{Ref: b.Ref, SHA: b.Inputs["sha"], Base: b.Inputs["base"], PRs: prs}
			},
			hasAuth: func(rc received) bool { return rc.r.Header.Get("Authorization") == "Bearer "+token }},
		{name: "gitlab",
			build: func(u string) citrigger.Trigger {
				return citrigger.GitLab{Project: "g/p", Token: token, BaseURL: u}
			},
			decode: func(t *testing.T, rc received) citrigger.Target {
				var b struct {
					Ref  string                        `json:"ref"`
					Vars []struct{ Key, Value string } `json:"variables"`
				}
				if err := json.Unmarshal(rc.body, &b); err != nil {
					t.Fatal(err)
				}
				v := map[string]string{}
				for _, kv := range b.Vars {
					v[kv.Key] = kv.Value
				}
				var prs []int
				for _, s := range strings.Split(v["BUZZSAW_PRS"], ",") {
					var n int
					if _, err := fmt.Sscan(s, &n); err == nil {
						prs = append(prs, n)
					}
				}
				return citrigger.Target{Ref: b.Ref, SHA: v["BUZZSAW_SHA"], Base: v["BUZZSAW_BASE"], PRs: prs}
			},
			hasAuth: func(rc received) bool { return rc.r.Header.Get("PRIVATE-TOKEN") == token }},
	}
}

// TestTriggerConformance is the contract every CI trigger with an HTTP call
// must meet: deliver the target exactly once, sign and authenticate when
// configured, fail on non-2xx and on cancellation, and never leak credentials
// into errors.
func TestTriggerConformance(t *testing.T) {
	want := citrigger.Target{Ref: "buzzsaw/queue/7", SHA: "abc123", Base: "main", PRs: []int{4, 9, 12}}
	for _, im := range impls() {
		t.Run(im.name, func(t *testing.T) {
			t.Run("DeliversTargetOnce", func(t *testing.T) {
				e := newEndpoint(t)
				if err := im.build(e.srv.URL).Trigger(context.Background(), want); err != nil {
					t.Fatal(err)
				}
				reqs := e.requests()
				if len(reqs) != 1 || reqs[0].r.Method != http.MethodPost {
					t.Fatalf("want exactly one POST, got %d", len(reqs))
				}
				if got := im.decode(t, reqs[0]); !reflect.DeepEqual(got, want) {
					t.Fatalf("delivered %+v, want %+v", got, want)
				}
			})
			t.Run("EmptyPRList", func(t *testing.T) {
				e := newEndpoint(t)
				if err := im.build(e.srv.URL).Trigger(context.Background(), citrigger.Target{Ref: "r", SHA: "s", Base: "main"}); err != nil {
					t.Fatal(err)
				}
				if len(e.requests()) != 1 {
					t.Fatal("want one request")
				}
			})
			checkOne := func(name, msg string, ok func(received) bool) {
				if ok == nil {
					return
				}
				t.Run(name, func(t *testing.T) {
					e := newEndpoint(t)
					_ = im.build(e.srv.URL).Trigger(context.Background(), want)
					if rc := e.requests(); len(rc) != 1 || !ok(rc[0]) {
						t.Fatal(msg)
					}
				})
			}
			checkOne("SignsBody", "signature missing or wrong", im.signed)
			checkOne("Authenticates", "credentials not sent", im.hasAuth)
			t.Run("FailsOnNon2xxWithoutLeakingSecrets", func(t *testing.T) {
				e := newEndpoint(t)
				e.setStatus(http.StatusBadGateway)
				err := im.build(e.srv.URL).Trigger(context.Background(), want)
				if err == nil {
					t.Fatal("non-2xx must be an error")
				}
				if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), token) {
					t.Fatalf("error leaks a credential: %v", err)
				}
			})
			t.Run("FailsWhenCancelled", func(t *testing.T) {
				e := newEndpoint(t)
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				if err := im.build(e.srv.URL).Trigger(ctx, want); err == nil {
					t.Fatal("cancelled context must be an error")
				}
				if n := len(e.requests()); n != 0 {
					t.Fatalf("cancelled trigger sent %d requests", n)
				}
			})
			t.Run("FailsWhenUnreachable", func(t *testing.T) {
				e := newEndpoint(t)
				url := e.srv.URL
				e.srv.Close()
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := im.build(url).Trigger(ctx, want); err == nil {
					t.Fatal("unreachable endpoint must be an error")
				}
			})
		})
	}
}

func TestOpenBuildsEachKindAndRejectsBadConfig(t *testing.T) {
	good := []citrigger.Options{
		{}, {Kind: "noop"}, {Kind: "webhook", URL: "http://x"}, {Kind: "tekton", URL: "http://x"},
		{Kind: "github-actions", Repo: "o/r", Workflow: "ci.yml"}, {Kind: "gitlab", Repo: "g/p"},
	}
	for _, o := range good {
		if tr, err := citrigger.Open(o); err != nil || tr == nil {
			t.Errorf("Open(%+v) = %v, %v", o, tr, err)
		}
	}
	bad := []citrigger.Options{{Kind: "webhook"}, {Kind: "tekton"}, {Kind: "github-actions", Repo: "o"}, {Kind: "gitlab"}, {Kind: "jenkins"}}
	for _, o := range bad {
		if _, err := citrigger.Open(o); err == nil {
			t.Errorf("Open(%+v) must fail", o)
		}
	}
}
