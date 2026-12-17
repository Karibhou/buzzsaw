package app

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

type fakeAPI struct {
	paths []string
	body  string
}

func (f *fakeAPI) Get(_ context.Context, path string, v any) error {
	f.paths = append(f.paths, path)
	if f.body != "" {
		return json.Unmarshal([]byte(f.body), v)
	}
	return json.Unmarshal([]byte(`[
	 {"html_url":"https://github.com/a/b/issues/1","body":"x <!-- buzzsaw:id=bz-aaaaaaaaaaaa -->"},
	 {"html_url":"https://github.com/a/b/pull/2","pull_request":{},"body":"<!-- buzzsaw:id=bz-bbbbbbbbbbbb -->"},
	 {"html_url":"https://github.com/a/b/issues/3","body":"no marker"},
	 {"html_url":"https://github.com/a/b/issues/4","body":"<!-- buzzsaw:id=bz-aaaaaaaaaaaa -->"}]`), v)
}

func TestIssueLinks(t *testing.T) {
	api := &fakeAPI{}
	links, err := IssueLinks(context.Background(), api, "a/b")
	if err != nil {
		t.Fatal(err)
	}
	if len(links) != 1 || links["bz-aaaaaaaaaaaa"] != "https://github.com/a/b/issues/1" {
		t.Errorf("%v", links)
	}
	if len(api.paths) != 1 || !strings.Contains(api.paths[0], "labels=buzzsaw") {
		t.Errorf("%v", api.paths)
	}
}

func TestQueueMerged(t *testing.T) {
	api := &fakeAPI{body: `{"items":[{"number":7},{"number":9}]}`}
	got, err := QueueMerged(context.Background(), api, "a/b", "v6", time.Date(2026, 12, 16, 1, 2, 3, 0, time.UTC))
	if err != nil || !got[7] || !got[9] || len(got) != 2 {
		t.Fatalf("%v %v", got, err)
	}
	if len(api.paths) != 1 || !strings.Contains(api.paths[0], "search/issues") || !strings.Contains(api.paths[0], "base%3Av6") || !strings.Contains(api.paths[0], "2026-12-16T01%3A02%3A03Z") {
		t.Errorf("%v", api.paths)
	}
}
