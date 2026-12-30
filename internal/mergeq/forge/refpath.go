package forge

import (
	"net/url"
	"strings"
)

// RefPath escapes a branch or ref prefix name for splicing into a REST
// endpoint path. The slashes that separate nested branch segments
// (fix/123-thing) stay literal because hosts address them as path segments,
// and every other character is escaped per segment, so a caller's value
// cannot steer the request off the intended endpoint with query or fragment
// metacharacters.
func RefPath(name string) string {
	var b strings.Builder
	for i, seg := range strings.Split(name, "/") {
		if i > 0 {
			b.WriteByte('/')
		}
		b.WriteString(url.PathEscape(seg))
	}
	return b.String()
}
