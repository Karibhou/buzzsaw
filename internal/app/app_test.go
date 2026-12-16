package app

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

type fakeAPI struct{ paths []string }

func (f *fakeAPI) Get(_ context.Context, path string, v any) error {
	f.paths = append(f.paths, path)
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
