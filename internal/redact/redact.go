// Package redact keeps credentials out of error text. A misbehaving
// endpoint can echo what it was given, and the bounded body an API client
// quotes in its error would otherwise carry the credential to
// operator-visible logs and the durable event log.
package redact

import "regexp"

// placeholder replaces a credential a misbehaving endpoint quoted back.
const placeholder = "[redacted]"

// Cred replaces every whole-word occurrence of tok in msg with
// [redacted]. An empty tok leaves msg untouched. The match is bounded to
// whole words: a short token that appears inside an ordinary word of the
// host's message must not mangle the reason.
func Cred(msg, tok string) string {
	if tok == "" {
		return msg
	}
	return regexp.MustCompile(`\b`+regexp.QuoteMeta(tok)+`\b`).ReplaceAllString(msg, placeholder)
}
