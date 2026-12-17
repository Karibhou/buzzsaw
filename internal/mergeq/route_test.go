package mergeq_test

import (
	"testing"

	"github.com/hivecommons/buzzsaw/internal/mergeq"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
)

func TestMatchPath(t *testing.T) {
	cases := []struct {
		pattern, path string
		want          bool
	}{
		{"*", "anything", true},
		{"*", "deep/nested/file.txt", true},
		{"*.md", "docs/readme.md", true},
		{"*.md", "docs/readme.txt", false},
		{"docs/", "docs/a.md", true},
		{"docs/", "docs/deep/a.md", true},
		{"docs/", "other/a.md", false},
		{"/docs", "docs", true},
		{"/docs", "other/docs", false},
		{"/docs/**", "docs/a/b.md", true},
		{"/docs/**", "docs", true}, // '**' matches zero or more segments
		{"a/**/b", "a/x/y/b", true},
		{"a/**/b", "a/b", true},
		{"/internal/*/x.go", "internal/mergeq/x.go", true},
		{"/internal/*/x.go", "internal/mergeq/deep/x.go", false},
		{"/internal/**/*.go", "internal/mergeq/deep/x.go", true},
	}
	for _, c := range cases {
		if got := mergeq.MatchPath(c.pattern, c.path); got != c.want {
			t.Errorf("matchPath(%q, %q) = %v, want %v", c.pattern, c.path, got, c.want)
		}
	}
}

func TestByPathPatterns(t *testing.T) {
	rules := []mergeq.PathPatternRule{
		{Pattern: "/docs/**", Lane: "docs"},
		{Pattern: "*.md", Lane: "docs"},
		{Pattern: "/internal/**", Lane: "core"},
	}
	const mixed = "mixed"
	cases := []struct {
		name  string
		files []string
		want  string
	}{
		{"one lane", []string{"docs/a.md", "docs/deep/b.txt"}, "docs"},
		{"pattern without slash", []string{"anywhere/readme.md"}, "docs"},
		{"other lane", []string{"internal/x.go", "internal/mergeq/y.go"}, "core"},
		{"several lanes", []string{"docs/a.md", "internal/x.go"}, mixed},
		{"no rule matches", []string{"cmd/main.go"}, mixed},
		{"no file list", nil, mixed},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := mergeq.ByPathPatterns(rules, mixed)(forge.PR{Files: c.files}); got != c.want {
				t.Fatalf("route = %q, want %q", got, c.want)
			}
		})
	}
}

func TestByCodeowners(t *testing.T) {
	rules := mergeq.ParseCodeowners(`
# owners
/docs/          @org/docs
*.md            @org/docs
/internal/      @org/core @org/docs
!/internal/secure/
/cmd/           @org/unmapped
/docs/shared/   @org/docs @org/unmapped
`)
	lane := func(owner string) string {
		switch owner {
		case "@org/docs":
			return "docs"
		case "@org/core":
			return "core"
		}
		return ""
	}
	const mixed = "mixed"
	cases := []struct {
		name  string
		files []string
		want  string
	}{
		{"last match wins", []string{"docs/x.md"}, "docs"}, // *.md and /docs/ agree
		{"pattern without slash", []string{"anywhere/readme.md"}, "docs"},
		{"two owners two lanes", []string{"internal/x.go"}, mixed},
		{"last rule owns the file", []string{"internal/x.md"}, mixed}, // /internal/ is after *.md
		{"negation clears owners", []string{"internal/secure/x.go"}, mixed},
		{"unmapped owner", []string{"cmd/main.go"}, mixed},
		{"owned and unowned files", []string{"docs/a.md", "go.mod"}, mixed},
		{"owned and unmapped files", []string{"docs/a.md", "cmd/main.go"}, mixed},
		{"owned and negated files", []string{"docs/a.md", "internal/secure/x.go"}, mixed},
		{"one mapped owner is enough", []string{"docs/shared/a.md"}, "docs"},
		{"no file list", nil, mixed},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := mergeq.ByCodeowners(rules, lane, mixed)(forge.PR{Files: c.files}); got != c.want {
				t.Fatalf("route = %q, want %q", got, c.want)
			}
		})
	}
}
