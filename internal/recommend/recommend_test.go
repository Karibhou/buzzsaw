package recommend

import (
	"encoding/json"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
)

func jsonTags(t reflect.Type) (all, required []string) {
	for i := 0; i < t.NumField(); i++ {
		tag := t.Field(i).Tag.Get("json")
		name, opts, _ := strings.Cut(tag, ",")
		all = append(all, name)
		if !strings.Contains(opts, "omitempty") {
			required = append(required, name)
		}
	}
	sort.Strings(all)
	sort.Strings(required)
	return
}

func TestSchemaMatchesStruct(t *testing.T) {
	b, err := os.ReadFile("../../docs/recommendation-schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var s struct {
		Required   []string                   `json:"required"`
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatal(err)
	}
	all, req := jsonTags(reflect.TypeOf(Recommendation{}))
	var props []string
	for k := range s.Properties {
		props = append(props, k)
	}
	sort.Strings(props)
	sort.Strings(s.Required)
	if !reflect.DeepEqual(props, all) {
		t.Errorf("schema properties %v != struct fields %v", props, all)
	}
	if !reflect.DeepEqual(s.Required, req) {
		t.Errorf("schema required %v != struct required %v", s.Required, req)
	}
}

func TestIDStable(t *testing.T) {
	a := ID("o/r", RuleDocsOnlySkip, Target{Workflow: "ci", Job: "lint"})
	tests := []struct {
		name string
		got  string
		same bool
	}{
		{"same inputs", ID("o/r", RuleDocsOnlySkip, Target{Workflow: "ci", Job: "lint"}), true},
		{"other repo", ID("o/x", RuleDocsOnlySkip, Target{Workflow: "ci", Job: "lint"}), false},
		{"other rule", ID("o/r", RuleDuplicateLanes, Target{Workflow: "ci", Job: "lint"}), false},
		{"other job", ID("o/r", RuleDocsOnlySkip, Target{Workflow: "ci", Job: "test"}), false},
		{"field boundary", ID("o/r", RuleDocsOnlySkip, Target{Workflow: "cil", Job: "int"}), false},
	}
	for _, tc := range tests {
		if (tc.got == a) != tc.same {
			t.Errorf("%s: got %s base %s", tc.name, tc.got, a)
		}
	}
}

func TestMarkerRoundTrip(t *testing.T) {
	r := Recommendation{ID: "bz-0123456789ab", Rule: RuleDocsOnlySkip, Title: "t", Labels: []string{BaseLabel}, Size: SizeS}
	is := ToIssue(r)
	id, ok := ExtractID(is.Body)
	if !ok || id != r.ID {
		t.Fatalf("marker not found: %q", is.Body)
	}
	if !strings.HasPrefix(is.Title, "[buzzsaw] ") {
		t.Error("title prefix")
	}
	if strings.ContainsAny(is.Body, "\u2013\u2014") {
		t.Error("dash characters in body")
	}
}
