// Self-tests: the suite and the host-mock helpers are themselves code, and
// the adapters' tests rest on them, so they run here against the in-memory
// host and small HTTP mocks.
package forgetest_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq/fake"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forgetest"
)

// refusingForge wraps the in-memory host so the suite's refused-landing case
// has a host that can refuse a merge for a reason other than a moved base.
type refusingForge struct {
	*fake.Forge
	refuse bool
}

func (f *refusingForge) FastForward(ctx context.Context, base, sha string) error {
	if f.refuse {
		return errors.New("branch protection refuses the update")
	}
	return f.Forge.FastForward(ctx, base, sha)
}

// The whole conformance suite must pass against the in-memory host, with the
// refusal knob wired, or every adapter test that leans on the suite is
// testing a broken oracle.
func TestSuitePassesAgainstInMemoryHost(t *testing.T) {
	forgetest.Run(t, func(t *testing.T) forgetest.Harness {
		now := time.Unix(0, 0)
		host := fake.New("main", func() time.Time { return now }, time.Minute)
		adapter := &refusingForge{Forge: host}
		h := forgetest.FakeHarness(host, adapter, &now)
		h.RefuseLanding = func() { adapter.refuse = true }
		return h
	})
}

func newHost(t *testing.T) (*fake.Forge, *httptest.ResponseRecorder) {
	t.Helper()
	now := time.Unix(0, 0)
	return fake.New("main", func() time.Time { return now }, time.Minute), httptest.NewRecorder()
}

func TestServeBranchAnswersAndMisses(t *testing.T) {
	host, w := newHost(t)
	tip, _ := host.BaseTip(context.Background(), "main")
	forgetest.ServeBranch(w, host, "main")
	var got struct {
		Commit struct {
			ID string `json:"id"`
		} `json:"commit"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Commit.ID != tip {
		t.Fatalf("ServeBranch wrote %q, want the tip %q", got.Commit.ID, tip)
	}
	w2 := httptest.NewRecorder()
	forgetest.ServeBranch(w2, host, "no-such-branch")
	if w2.Code != http.StatusNotFound {
		t.Fatalf("missing branch status = %d, want 404", w2.Code)
	}
}

func TestServeBranchListAndDelete(t *testing.T) {
	host, w := newHost(t)
	tip, _ := host.BaseTip(context.Background(), "main")
	host.CreateRef("buzzsaw/queue/one", tip)
	host.CreateRef("buzzsaw/queue/two", tip)
	forgetest.ServeBranchList(w, host, "name")
	var list []map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list) != 3 {
		t.Fatalf("branch list = %v, want every ref including main", list)
	}
	dw := httptest.NewRecorder()
	forgetest.ServeDeleteBranch(dw, host, "buzzsaw/queue/one")
	if dw.Code != http.StatusNoContent {
		t.Fatalf("delete status = %d, want 204", dw.Code)
	}
	if _, ok := host.RefSHA("buzzsaw/queue/one"); ok {
		t.Fatal("ServeDeleteBranch left the ref behind")
	}
	dw2 := httptest.NewRecorder()
	forgetest.ServeDeleteBranch(dw2, host, "buzzsaw/queue/one")
	if dw2.Code != http.StatusNotFound {
		t.Fatalf("second delete status = %d, want 404", dw2.Code)
	}
}

func TestWriteJSONBodyAndCode(t *testing.T) {
	w := httptest.NewRecorder()
	forgetest.WriteJSON(w, http.StatusCreated, map[string]int{"n": 1})
	if w.Code != http.StatusCreated {
		t.Fatalf("code = %d, want 201", w.Code)
	}
	if got := w.Body.String(); got != `{"n":1}`+"\n" {
		t.Fatalf("body = %q", got)
	}
	empty := httptest.NewRecorder()
	forgetest.WriteJSON(empty, http.StatusOK, nil)
	if empty.Body.Len() != 0 {
		t.Fatalf("nil body wrote %q", empty.Body.String())
	}
}

func request(t *testing.T, raw string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, "http://host"+raw, nil)
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func TestSlicePageSlicesLikeAHost(t *testing.T) {
	tests := []struct {
		raw   string
		param string
		def   int
		items int
		lo    int
		hi    int
	}{
		{"", "per_page", 30, 100, 0, 30},
		{"?per_page=10", "per_page", 30, 100, 0, 10},
		{"?per_page=10&page=3", "per_page", 30, 100, 20, 30},
		{"?limit=7&page=2", "limit", 50, 10, 7, 10},
		{"?per_page=0&page=0", "per_page", 5, 10, 0, 5},
		{"?per_page=-3&page=-1", "per_page", 5, 10, 0, 5},
		{"?page=99", "per_page", 5, 10, 10, 10},
	}
	for _, tc := range tests {
		lo, hi := forgetest.SlicePage(request(t, tc.raw), tc.param, tc.def, tc.items)
		if lo != tc.lo || hi != tc.hi {
			t.Errorf("SlicePage(%q) = %d, %d; want %d, %d", tc.raw, lo, hi, tc.lo, tc.hi)
		}
	}
}

func TestGreenFillers(t *testing.T) {
	runs := forgetest.GreenCheckRuns("check", 3)
	if len(runs) != 3 {
		t.Fatalf("GreenCheckRuns(3) = %d entries", len(runs))
	}
	for i, r := range runs {
		if r["status"] != "completed" || r["conclusion"] != "success" {
			t.Fatalf("check run %d = %v, want a green filler", i, r)
		}
		if want := fmt.Sprintf("check-%03d", i); r["name"] != want {
			t.Fatalf("check run %d name = %v, want %q", i, r["name"], want)
		}
	}
	sts := forgetest.GreenStatuses("ctx", 2)
	if len(sts) != 2 || sts[0]["state"] != "success" || sts[1]["context"] != "ctx-001" {
		t.Fatalf("GreenStatuses(2) = %v", sts)
	}
}

func TestLiveCallDecodesAndToleratesMissing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json":
			_, _ = w.Write([]byte(`{"answer":42}`))
		case "/raw":
			_, _ = w.Write([]byte("plain body"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	var out struct {
		Answer int `json:"answer"`
	}
	code := forgetest.LiveCall(t, http.MethodGet, srv.URL+"/json", "Authorization", "token x", nil, &out)
	if code != http.StatusOK || out.Answer != 42 {
		t.Fatalf("json call: status %d, answer %d", code, out.Answer)
	}
	var raw []byte
	rawCode := forgetest.LiveCall(t, http.MethodGet, srv.URL+"/raw", "Authorization", "token x", nil, &raw)
	if rawCode != http.StatusOK || string(raw) != "plain body" {
		t.Fatalf("raw call: status %d, body %q", rawCode, raw)
	}
	if code := forgetest.LiveCall(t, http.MethodDelete, srv.URL+"/gone", "Authorization", "token x", nil, nil); code != http.StatusNotFound {
		t.Fatalf("missing status = %d, want 404", code)
	}
}

// tipClient is the smallest adapter RateBudgetFromHeaders accepts: one that
// makes a BaseTip request and reports the budget its response advertised.
type tipClient struct {
	forge.Forge
	base string
	tr   *forge.RateTracker
}

func (c *tipClient) BaseTip(ctx context.Context, _ string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/branch", nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	c.tr.Note(resp)
	var body struct {
		Commit struct {
			ID string `json:"id"`
		} `json:"commit"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return "", err
	}
	return body.Commit.ID, nil
}

func (c *tipClient) RateBudget() (forge.RateBudget, bool) { return c.tr.Budget() }

func TestRateBudgetFromHeadersContract(t *testing.T) {
	forgetest.RateBudgetFromHeaders(t, "X-Remaining", "X-Reset",
		`{"commit":{"id":"abc"}}`,
		func(baseURL string) forge.Forge {
			return &tipClient{base: baseURL, tr: forge.NewRateTracker("X-Remaining", "X-Reset")}
		})
}
