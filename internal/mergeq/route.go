package mergeq

import (
	"path"
	"strings"

	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
)

// PathRule sends PRs touching Prefix (a directory prefix or exact path) to Lane.
type PathRule struct {
	Prefix string
	Lane   string
}

func under(file, prefix string) bool {
	prefix = strings.Trim(prefix, "/")
	file = strings.TrimPrefix(file, "/")
	return prefix == "" || file == prefix || strings.HasPrefix(file, prefix+"/")
}

// ByPath routes a PR by the first rule, in rule order, that matches any file it
// touches. A PR matching no rule, or with unknown files, goes to fallback. A PR
// spanning several lanes goes to the earliest rule's lane, so ordering rules by
// how contended their lane is keeps cross-cutting changes in one place.
func ByPath(rules []PathRule, fallback string) Router {
	return func(p forge.PR) string {
		for _, r := range rules {
			for _, f := range p.Files {
				if under(f, r.Prefix) {
					return r.Lane
				}
			}
		}
		return fallback
	}
}

type ownerRule struct {
	pattern string
	owners  []string
}

// ByOwners routes by CODEOWNERS: it parses the file text, finds the owners of
// each touched path (the last matching line wins, as on GitHub) and routes the
// PR to the lane of the first owner found in ownerLane. Anything unowned,
// unmapped or with unknown files goes to fallback. Supported patterns: `*`,
// `*.ext`, `dir/`, `/dir/`, `/path/file`, and a bare name matched at any depth;
// `**` and negation are not supported.
func ByOwners(codeowners string, ownerLane map[string]string, fallback string) Router {
	var rules []ownerRule
	for _, line := range strings.Split(codeowners, "\n") {
		if i := strings.Index(line, "#"); i >= 0 {
			line = line[:i]
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		rules = append(rules, ownerRule{pattern: fields[0], owners: fields[1:]})
	}
	return func(p forge.PR) string {
		for _, f := range p.Files {
			var owners []string
			for _, r := range rules {
				if ownsPath(r.pattern, f) {
					owners = r.owners
				}
			}
			for _, o := range owners {
				if lane, ok := ownerLane[o]; ok {
					return lane
				}
			}
		}
		return fallback
	}
}

func ownsPath(pattern, file string) bool {
	file = strings.TrimPrefix(file, "/")
	switch {
	case pattern == "*":
		return true
	case strings.HasSuffix(pattern, "/"):
		dir := strings.Trim(pattern, "/")
		if strings.HasPrefix(pattern, "/") {
			return under(file, dir)
		}
		return strings.HasPrefix(file, dir+"/") || strings.Contains(file, "/"+dir+"/")
	case strings.HasPrefix(pattern, "/"):
		pat := strings.TrimPrefix(pattern, "/")
		if ok, _ := path.Match(pat, file); ok {
			return true
		}
		return under(file, pat)
	default:
		if strings.Contains(pattern, "/") {
			ok, _ := path.Match(pattern, file)
			return ok || under(file, pattern)
		}
		for _, seg := range strings.Split(file, "/") {
			if ok, _ := path.Match(pattern, seg); ok {
				return true
			}
		}
		return false
	}
}
