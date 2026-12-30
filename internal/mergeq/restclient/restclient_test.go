package restclient

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDoSendsHeadersAndDecodes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/x" || r.Method != http.MethodPost {
			t.Errorf("got %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("PRIVATE-TOKEN") != "tok" {
			t.Errorf("auth header = %q", r.Header.Get("PRIVATE-TOKEN"))
		}
		if r.Header.Get("Accept") != "application/json" || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("headers: %v", r.Header)
		}
		_, _ = w.Write([]byte(`{"n":7}`))
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL + "/", HeaderName: "PRIVATE-TOKEN", HeaderVal: "tok"}
	var out struct{ N int }
	st, err := c.Do(context.Background(), http.MethodPost, "/api/x", map[string]int{"a": 1}, &out)
	if err != nil || st != 200 || out.N != 7 {
		t.Fatalf("st=%d err=%v out=%+v", st, err, out)
	}
}

func TestDoOmitsEmptyAuthAndContentType(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := r.Header["Authorization"]; ok {
			t.Error("auth header sent with empty value")
		}
		if r.Header.Get("Content-Type") != "" {
			t.Error("content type sent without body")
		}
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, HeaderName: "Authorization"}
	if _, err := c.Do(context.Background(), http.MethodGet, "/", nil, nil); err != nil {
		t.Fatal(err)
	}
}

func TestDoDryRunRefusesWritesOnly(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls++ }))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, DryRun: true}
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		if _, err := c.Do(context.Background(), m, "/", nil, nil); !errors.Is(err, ErrDryRun) {
			t.Fatalf("%s: err = %v, want ErrDryRun", m, err)
		}
	}
	if calls != 0 {
		t.Fatalf("dry run sent %d requests", calls)
	}
	if _, err := c.Do(context.Background(), http.MethodGet, "/", nil, nil); err != nil || calls != 1 {
		t.Fatalf("GET: err=%v calls=%d", err, calls)
	}
}

func TestDoAPIErrorTruncatesBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(" " + strings.Repeat("x", 1000)))
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL}
	st, err := c.Do(context.Background(), http.MethodGet, "/", nil, nil)
	if st != http.StatusConflict || Status(err) != http.StatusConflict {
		t.Fatalf("st=%d err=%v", st, err)
	}
	var ae *APIError
	if !errors.As(err, &ae) || len(ae.Body) > maxErrBody {
		t.Fatalf("body not truncated: %d", len(ae.Body))
	}
}

func TestDoBadJSONAndMarshalErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("not json")) }))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL}
	var out map[string]any
	if _, err := c.Do(context.Background(), http.MethodGet, "/", nil, &out); err == nil {
		t.Fatal("want decode error")
	}
	if _, err := c.Do(context.Background(), http.MethodPost, "/", make(chan int), nil); err == nil {
		t.Fatal("want marshal error")
	}
}

func TestDoAPIErrorRedactsCredential(t *testing.T) {
	cases := []struct {
		name      string
		headerVal string
		body      string
		want      string
	}{
		{name: "scheme-qualified header value echoed whole",
			headerVal: "token sekrit", body: "bad token sekrit for repo",
			want: "forge: HTTP 500: bad [redacted] for repo"},
		{name: "credential alone echoed",
			headerVal: "token sekrit", body: "invalid token: sekrit",
			want: "forge: HTTP 500: invalid token: [redacted]"},
		{name: "bare header value echoed",
			headerVal: "sekrit", body: "denied: sekrit",
			want: "forge: HTTP 500: denied: [redacted]"},
		{name: "a short credential inside a word does not mangle the reason",
			headerVal: "token t", body: "Update is not a fast forward",
			want: "forge: HTTP 500: Update is not a fast forward"},
		{name: "no credential leaves the reason",
			body: "plain reason", want: "forge: HTTP 500: plain reason"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
				fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()
			c := &Client{BaseURL: srv.URL, HeaderName: "Authorization", HeaderVal: tc.headerVal}
			_, err := c.Do(context.Background(), http.MethodGet, "/", nil, nil)
			if err == nil || err.Error() != tc.want {
				t.Fatalf("err=%v, want %q", err, tc.want)
			}
		})
	}
}

func TestStatusNonAPIError(t *testing.T) {
	if Status(errors.New("boom")) != 0 || Status(nil) != 0 {
		t.Fatal("non-API errors must report 0")
	}
}
