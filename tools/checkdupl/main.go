// Command checkdupl fails lint when dupl reports a match absent from the baseline.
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

	baseline := make(map[string]int)
	if !printBaseline {
		data, err := os.ReadFile(baselineFile)
		if err != nil {
			return err
		}
		for _, key := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			baseline[key]++
		}
	}

	var keys []string
	var foundNew bool
	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		if line == "" {
			continue
		}
		key, err := findingKey(line)
		if err != nil {
			return err
		}
		switch {
		case printBaseline:
			keys = append(keys, key)
		case baseline[key] > 0:
			baseline[key]--
		default:
			fmt.Fprintln(os.Stderr, line)
			foundNew = true
		}
	}
	if printBaseline {
		sort.Strings(keys)
		for _, key := range keys {
			fmt.Println(key)
		}
	}
	if foundNew {
		return fmt.Errorf("new Go duplication detected")
	}
	return nil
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
