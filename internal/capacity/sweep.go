package capacity

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/hivecommons/buzzsaw/internal/envknob"
)

const (
	// EnvStateRetention sets how long a capacity state file no manager holds
	// is kept after its last write, as a Go duration.
	EnvStateRetention = "BUZZSAW_CAPACITY_STATE_RETENTION"
	// DefaultStateRetention matches the history store retention: a repo idle
	// this long has no detector timing worth resuming.
	DefaultStateRetention = 7 * 24 * time.Hour
	// minStateRetention keeps the sweep from removing the state of a repo
	// that is only between panel refreshes.
	minStateRetention = time.Hour

	stateExt  = ".json"
	tmpPrefix = ".capacity-"
)

// StateRetentionFromEnv reads BUZZSAW_CAPACITY_STATE_RETENTION, defaulting to
// 7 days; a value below one hour keeps the default.
func StateRetentionFromEnv() time.Duration {
	return envknob.DurationAtLeast(EnvStateRetention, DefaultStateRetention, minStateRetention)
}

// StateDir is the directory StatePath writes under cacheDir.
func StateDir(cacheDir string) string { return filepath.Join(cacheDir, stateSubdir) }

// Sweep removes the state files and leftover temp files in dir last written
// before now minus retention, except the paths in held (managers still in
// memory) and a state that records an open capacity issue: dropping that
// would make the next panel for the repo file a duplicate issue. A missing
// directory is not an error.
func Sweep(dir string, now time.Time, retention time.Duration, held map[string]bool) error {
	ents, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	cut := now.Add(-retention)
	var errs []error
	for _, e := range ents {
		path := filepath.Join(dir, e.Name())
		temp := strings.HasPrefix(e.Name(), tmpPrefix)
		ours := temp || filepath.Ext(path) == stateExt
		if !ours || !e.Type().IsRegular() || held[path] {
			continue
		}
		info, err := e.Info()
		if err == nil && info.ModTime().Before(cut) && (temp || !openIssue(path)) {
			err = os.Remove(path)
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// openIssue reports whether the state file at path records an open capacity
// issue. An unreadable or corrupt file records none: the manager would start
// from an empty state anyway.
func openIssue(path string) bool {
	st, err := LoadState(path)
	return err == nil && st.Active && st.Issue != nil
}
