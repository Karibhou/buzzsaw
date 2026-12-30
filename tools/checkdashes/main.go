// Command checkdashes fails lint when a file in the repository holds an em
// or en dash, which the conventions in CONTRIBUTING.md rule out.
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// The dashes are written as escapes so this file passes its own check.
const (
	enDash = "\u2013"
	emDash = "\u2014"
)

func main() {
	dir := flag.String("dir", ".", "directory inside the git work tree to check")
	flag.Parse()
	if err := run(*dir, os.Stderr); err != nil {
		log.Fatal(err)
	}
}

// run reports every line under dir that holds a dash to out, and returns an
// error when there is one.
func run(dir string, out io.Writer) error {
	paths, err := listFiles(dir)
	if err != nil {
		return err
	}
	var found int
	for _, path := range paths {
		data, err := readText(filepath.Join(dir, path))
		if err != nil {
			return err
		}
		for _, f := range findDashes(data) {
			fmt.Fprintf(out, "%s:%s\n", path, f)
			found++
		}
	}
	if found > 0 {
		return fmt.Errorf("em or en dash found on %d line(s); reword with a comma, colon or parentheses", found)
	}
	return nil
}

// listFiles returns the tracked files under dir plus the untracked ones git
// does not ignore, so a new file is checked before it is committed.
func listFiles(dir string) ([]string, error) {
	cmd := exec.Command("git", "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	cmd.Dir = dir
	cmd.Stderr = os.Stderr
	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("list files: %w", err)
	}
	return strings.FieldsFunc(string(output), func(r rune) bool { return r == 0 }), nil
}

// readText returns the content of a regular text file. It returns nothing
// for a file deleted from the work tree but still in the index, for symlinks
// and submodules, and for binary files (those holding a NUL byte).
func readText(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil || bytes.IndexByte(data, 0) >= 0 {
		return nil, err
	}
	return data, nil
}

// findDashes returns "<line number>: <line>" for each line holding a dash.
func findDashes(data []byte) []string {
	var found []string
	for i, line := range strings.Split(string(data), "\n") {
		if strings.Contains(line, enDash) || strings.Contains(line, emDash) {
			found = append(found, fmt.Sprintf("%d: %s", i+1, strings.TrimSpace(line)))
		}
	}
	return found
}
