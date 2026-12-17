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

// PathPatternRule routes files matching Pattern to Lane. Pattern syntax follows
// CODEOWNERS: a leading slash anchors the pattern at the root, a trailing
// slash matches everything inside a directory, a pattern without a slash
// matches a file name at any depth, '*' matches within one path segment and
// '**' across segments.
type PathPatternRule struct {
	Pattern string
	Lane    string
}

// ByPathPatterns routes an admitted PR by the files it touches: a PR whose files all
// match rules of one lane routes there. A PR that touches several lanes,
// matches no rule, or comes from a forge that does not list files routes to
// mixed, which must be one of the lanes. The first matching rule wins.
func ByPathPatterns(rules []PathPatternRule, mixed string) Router {
	return func(p forge.PR) string {
		if len(p.Files) == 0 {
			return mixed
		}
		lanes := map[string]bool{}
		for _, f := range p.Files {
			l := mixed
			for _, r := range rules {
				if MatchPath(r.Pattern, f) {
					l = r.Lane
					break
				}
			}
			lanes[l] = true
		}
		return onlyLane(lanes, mixed)
	}
}

// CodeownersRule is one CODEOWNERS line. Negate removes the ownership every
// earlier matching rule granted instead of adding its own.
type CodeownersRule struct {
	Pattern string
	Owners  []string
	Negate  bool
}

// ParseCodeowners parses CODEOWNERS text: lines of "pattern owner...", in file
// order. Blank lines and '#' comments are skipped.
func ParseCodeowners(text string) []CodeownersRule {
	var out []CodeownersRule
	for _, line := range strings.Split(text, "\n") {
		if line = strings.TrimSpace(line); line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		r := CodeownersRule{Pattern: strings.TrimPrefix(fields[0], "\"")}
		r.Pattern = strings.TrimSuffix(r.Pattern, "\"")
		r.Owners = fields[1:]
		if strings.HasPrefix(fields[0], "!") {
			r.Negate = true
			r.Pattern = strings.TrimPrefix(r.Pattern, "!")
		}
		if r.Pattern != "" || len(r.Owners) > 0 {
			out = append(out, r)
		}
	}
	return out
}

// ByCodeowners routes by CODEOWNERS ownership: a file's owners are those on
// the last matching pattern, and a negation clears them. lane maps an owner to
// a lane name; owners it maps to "" are ignored. A PR whose files all resolve
// to one lane routes there. A PR with several lanes, any file without a
// mapped owner, or no file list routes to mixed.
func ByCodeowners(rules []CodeownersRule, lane func(owner string) string, mixed string) Router {
	return func(p forge.PR) string {
		if len(p.Files) == 0 {
			return mixed
		}
		lanes := map[string]bool{}
		for _, f := range p.Files {
			mapped := false
			for _, o := range ownersOf(rules, f) {
				if l := lane(o); l != "" {
					mapped = true
					lanes[l] = true
				}
			}
			if !mapped {
				return mixed
			}
		}
		return onlyLane(lanes, mixed)
	}
}

// ownersOf returns the owners of path: those on the last matching rule, which
// a negation clears.
func ownersOf(rules []CodeownersRule, path string) []string {
	var owners []string
	for _, r := range rules {
		if MatchPath(r.Pattern, path) {
			owners = nil
			if !r.Negate {
				owners = r.Owners
			}
		}
	}
	return owners
}

// onlyLane returns the single lane in lanes, or mixed when lanes is empty or
// holds more than one.
func onlyLane(lanes map[string]bool, mixed string) string {
	if len(lanes) != 1 {
		return mixed
	}
	for l := range lanes {
		return l
	}
	return mixed
}

// MatchPath reports whether path matches a CODEOWNERS-style pattern: a leading
// slash anchors the pattern at the root, a trailing slash matches everything
// inside a directory, a pattern without a slash matches a file name at any
// depth, '*' matches within one path segment and '**' across zero or more
// segments.
func MatchPath(pattern, path string) bool {
	anchored := strings.HasPrefix(pattern, "/")
	pattern = strings.TrimPrefix(pattern, "/")
	if pattern == "" {
		return true // the root pattern owns everything
	}
	segs := strings.Split(pattern, "/")
	if segs[len(segs)-1] == "" { // trailing slash: everything inside the directory
		segs = segs[:len(segs)-1]
		if len(segs) == 0 {
			return true
		}
		return matchSegs(append(segs, "**"), strings.Split(path, "/"))
	}
	ps := strings.Split(path, "/")
	if !anchored && len(segs) == 1 { // no slash: the file name at any depth
		for _, seg := range ps {
			if matchSegs(segs, []string{seg}) {
				return true
			}
		}
		return false
	}
	return matchSegs(segs, ps)
}

// matchSegs matches pattern segments against path segments: "**" matches zero
// or more path segments, "*" matches within one segment.
func matchSegs(pat, path []string) bool {
	switch {
	case len(pat) == 0:
		return len(path) == 0
	case pat[0] == "**":
		return matchSegs(pat[1:], path) || (len(path) > 0 && matchSegs(pat, path[1:]))
	case len(path) == 0 || !segMatch(pat[0], path[0]):
		return false
	default:
		return matchSegs(pat[1:], path[1:])
	}
}

// segMatch reports whether one path segment matches one pattern segment,
// with '*' matching any run of characters.
func segMatch(pat, seg string) bool {
	px, sx, star, mark := 0, 0, -1, -1
	for sx < len(seg) {
		switch {
		case px < len(pat) && pat[px] == seg[sx]:
			px++
			sx++
		case px < len(pat) && pat[px] == '*':
			star, mark = px, sx
			px++
		case star >= 0:
			mark++
			sx = mark
			px = star + 1
		default:
			return false
		}
	}
	for px < len(pat) && pat[px] == '*' {
		px++
	}
	return px == len(pat)
}
