// Command checkdupl fails lint when dupl reports a match absent from the
// baseline, or when a baseline entry matches no current duplicate.
package main

import (
	"bytes"
	"crypto/sha256"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const (
	baselineFile = ".dupl-baseline"
	threshold    = "30"
)

var location = regexp.MustCompile(`^(.+):([0-9]+)-([0-9]+)$`)

func main() {
	printBaseline := flag.Bool("print-baseline", false, "print fingerprints of current matches")
	flag.Parse()
	if err := run(*printBaseline); err != nil {
		log.Fatal(err)
	}
}

func run(printBaseline bool) error {
	cmd := exec.Command("go", "tool", "dupl", "-threshold", threshold, "-plumbing", ".")
	cmd.Stderr = os.Stderr
	output, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("run dupl: %w", err)
	}

	var baselineKeys []string
	if !printBaseline {
		data, err := os.ReadFile(baselineFile)
		if err != nil {
			return err
		}
		baselineKeys = strings.Split(strings.TrimSpace(string(data)), "\n")
	}

	var matches []finding
	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		if line == "" {
			continue
		}
		key, err := findingKey(line)
		if err != nil {
			return err
		}
		matches = append(matches, finding{line: line, key: key})
	}
	if printBaseline {
		keys := make([]string, 0, len(matches))
		for _, match := range matches {
			keys = append(keys, match.key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			fmt.Println(key)
		}
		return nil
	}

	newLines, stale := compare(baselineKeys, matches)
	for _, line := range newLines {
		fmt.Fprintln(os.Stderr, line)
	}
	for _, key := range stale {
		fmt.Fprintf(os.Stderr, "stale baseline entry: %s\n", key)
	}
	switch {
	case len(newLines) > 0 && len(stale) > 0:
		return fmt.Errorf("new Go duplication detected and %d stale %s entries", len(stale), baselineFile)
	case len(newLines) > 0:
		return fmt.Errorf("new Go duplication detected")
	case len(stale) > 0:
		return fmt.Errorf("%d stale %s entries match no current duplicate; remove them", len(stale), baselineFile)
	}
	return nil
}

// finding is one dupl match: its raw output line and its baseline key.
type finding struct {
	line string
	key  string
}

// compare matches current dupl findings against the baseline keys. It returns
// the output lines of findings the baseline does not cover and, sorted, the
// baseline keys no current finding consumed. A key listed n times in the
// baseline covers n findings.
func compare(baselineKeys []string, matches []finding) (newLines, stale []string) {
	baseline := make(map[string]int)
	for _, key := range baselineKeys {
		if key != "" {
			baseline[key]++
		}
	}
	for _, match := range matches {
		if baseline[match.key] > 0 {
			baseline[match.key]--
			continue
		}
		newLines = append(newLines, match.line)
	}
	for key, count := range baseline {
		for range count {
			stale = append(stale, key)
		}
	}
	sort.Strings(stale)
	return newLines, stale
}

func findingKey(line string) (string, error) {
	left, right, ok := strings.Cut(line, ": duplicate of ")
	if !ok {
		return "", fmt.Errorf("unexpected dupl output: %q", line)
	}
	first, err := fragmentKey(left)
	if err != nil {
		return "", err
	}
	second, err := fragmentKey(right)
	if err != nil {
		return "", err
	}
	return first + " = " + second, nil
}

func fragmentKey(fragment string) (string, error) {
	match := location.FindStringSubmatch(fragment)
	if match == nil {
		return "", fmt.Errorf("invalid dupl location: %q", fragment)
	}
	path := match[1]
	start, startErr := strconv.Atoi(match[2])
	end, endErr := strconv.Atoi(match[3])
	if startErr != nil || endErr != nil || start < 1 || end < start {
		return "", fmt.Errorf("invalid dupl location: %q", fragment)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	lines := bytes.Split(data, []byte("\n"))
	if end > len(lines) {
		return "", fmt.Errorf("dupl location outside source file: %q", fragment)
	}
	source := bytes.Join(lines[start-1:end], []byte("\n"))
	return fmt.Sprintf("%s %x", path, sha256.Sum256(source)), nil
}
