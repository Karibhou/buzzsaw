package diskcache

import (
	"fmt"
	"strings"
	"sync"
)

// otherSurface is the label every cache key without a registered prefix is
// counted under, so a key no linked consumer declared cannot grow the
// /metrics exposition.
const otherSurface = "other"

// surfaces is the registry of cache key prefixes to /metrics labels. It is
// the open replacement for the closed prefix switch the disk cache once
// carried inside the GitHub adapter: a consumer declares its own prefix with
// RegisterSurface instead of another package editing a switch on the
// consumer's behalf.
var surfaces = struct {
	mu sync.RWMutex
	m  map[string]string
}{m: map[string]string{}}

// RegisterSurface declares that cache keys starting with prefix are counted
// under label in the /metrics exposition, so a cache consumer owns its own
// surface. Registering a prefix twice with the same label is a no-op; a
// different label for a known prefix panics, because one prefix counted
// under two labels would silently split a surface. Consumers register from
// an init function, so the label set of a running binary is exactly the set
// of surfaces its linked backends declared.
func RegisterSurface(prefix, label string) {
	surfaces.mu.Lock()
	defer surfaces.mu.Unlock()
	if old, ok := surfaces.m[prefix]; ok {
		if old != label {
			panic(fmt.Sprintf("diskcache: surface prefix %q is already registered as %q", prefix, old))
		}
		return
	}
	surfaces.m[prefix] = label
}

// surfaceFor maps a cache key to its /metrics label: the label of the
// longest registered prefix the key starts with, or other when no registered
// prefix matches.
func surfaceFor(key string) string {
	surfaces.mu.RLock()
	defer surfaces.mu.RUnlock()
	match := ""
	label := otherSurface
	for prefix, l := range surfaces.m {
		if len(prefix) > len(match) && strings.HasPrefix(key, prefix) {
			match, label = prefix, l
		}
	}
	return label
}
