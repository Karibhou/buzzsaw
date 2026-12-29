// Command checkcoverage fails CI when the total statement coverage of a
// Go coverage profile drops below the floor recorded in .coverage-floor.
package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
)

func main() {
	profile := flag.String("profile", "coverage.out", "Go coverage profile to measure")
	floorFile := flag.String("floor", ".coverage-floor", "file holding the coverage floor in percent")
	flag.Parse()
	if err := run(*profile, *floorFile); err != nil {
		log.Fatal(err)
	}
}

func run(profilePath, floorPath string) error {
	floor, err := readFloor(floorPath)
	if err != nil {
		return err
	}
	total, err := totalCoverage(profilePath)
	if err != nil {
		return err
	}
	fmt.Printf("Total statement coverage (measured): %.1f%%\n", total)
	fmt.Printf("Coverage floor recorded in %s: %.1f%%\n", floorPath, floor)
	if total < floor {
		return fmt.Errorf("total statement coverage %.1f%% is below the %.1f%% floor recorded in %s; raise coverage, or record a new floor in the same change", total, floor, floorPath)
	}
	return nil
}

// readFloor parses the coverage floor, a percentage, from the floor file.
// Blank lines and lines starting with # are comments.
func readFloor(path string) (float64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, fmt.Errorf("read coverage floor: %w", err)
	}
	var value float64
	var found bool
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		v, err := strconv.ParseFloat(line, 64)
		if err != nil || v < 0 || v > 100 {
			return 0, fmt.Errorf("coverage floor %q in %s must be a percentage between 0 and 100", line, path)
		}
		if found {
			return 0, fmt.Errorf("%s holds more than one floor value", path)
		}
		value, found = v, true
	}
	if !found {
		return 0, fmt.Errorf("%s holds no coverage floor", path)
	}
	return value, nil
}

// totalCoverage computes the profile's total statement coverage, the same
// figure `go tool cover -func` prints on its total line: covered statements
// divided by all statements, in percent. A block counts as covered when its
// hit count is above zero.
func totalCoverage(path string) (float64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, fmt.Errorf("read coverage profile: %w", err)
	}
	var covered, statements int
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "mode:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 3 {
			return 0, fmt.Errorf("unexpected coverage profile line %q", line)
		}
		stmts, stmtErr := strconv.Atoi(fields[1])
		count, countErr := strconv.Atoi(fields[2])
		if stmtErr != nil || countErr != nil || stmts < 0 || count < 0 {
			return 0, fmt.Errorf("unexpected coverage profile line %q", line)
		}
		statements += stmts
		if count > 0 {
			covered += stmts
		}
	}
	if statements == 0 {
		return 0, fmt.Errorf("coverage profile %s holds no statements", path)
	}
	return 100 * float64(covered) / float64(statements), nil
}
