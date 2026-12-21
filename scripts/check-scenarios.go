//go:build ignore

// Command check-scenarios checks test references in the root or integration module.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

func main() {
	log.SetFlags(0)
	isIntegration := flag.Bool("integration", false, "check scenarios in integration package directories")
	flag.Parse()

	root := "tests"
	if *isIntegration {
		root = "."
	}

	tests, err := listTests()
	if err != nil {
		log.Fatal(err)
	}

	covered := make(map[string]bool)
	var count int

	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if d.IsDir() && path == filepath.Join("tests", "integration") {
			return filepath.SkipDir
		}

		if *isIntegration && filepath.Dir(path) == "." {
			return nil
		}

		if !strings.HasSuffix(path, ".scenarios") {
			return nil
		}

		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}

		n, err := checkFile(string(data), tests, covered)
		if err != nil {
			return fmt.Errorf("%s:%w", path, err)
		}

		count += n

		return nil
	})
	if err != nil {
		log.Fatal(err)
	}

	var missing []string

	for _, name := range slices.Sorted(maps.Keys(tests)) {
		if !covered[name] {
			missing = append(missing, name)
		}
	}

	if len(missing) > 0 {
		log.Fatalf("Missing scenarios for %s", strings.Join(missing, ", "))
	}

	fmt.Printf("%d tests linked to %d scenarios\n", len(tests), count)
}

func listTests() (map[string]string, error) {
	cmd := exec.Command("go", "test", "-json", "-list", "^Test", "./...")
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("list tests: %w\n%s", err, out)
	}

	tests := make(map[string]string)
	dec := json.NewDecoder(bytes.NewReader(out))
	for dec.More() {
		var event struct{ Package, Output string }

		if err := dec.Decode(&event); err != nil {
			return nil, fmt.Errorf("decode test event: %w", err)
		}

		name := strings.TrimSpace(event.Output)
		if !strings.HasPrefix(name, "Test") {
			continue
		}

		if prev, ok := tests[name]; ok {
			return nil, fmt.Errorf("ambiguous test %s in %s and %s", name, prev, event.Package)
		}

		tests[name] = event.Package
	}

	if len(tests) == 0 {
		return nil, fmt.Errorf("no tests found")
	}

	return tests, nil
}

func checkFile(data string, tests map[string]string, covered map[string]bool) (int, error) {
	var (
		refs               []string
		count, start, step int
	)

	steps := []string{"Given", "When", "Then"}
	for i, line := range strings.Split(data, "\n") {
		line = strings.TrimSpace(line)
		isReference := strings.HasPrefix(line, "# Test")
		isScenario := strings.HasPrefix(line, "Scenario:") || strings.HasPrefix(line, "Scenario Outline:")

		if (isReference || isScenario) && start != 0 && step < len(steps) {
			return 0, fmt.Errorf("%d: missing %s", start, steps[step])
		}

		switch {
		case isReference:
			if len(refs) > 0 {
				return 0, fmt.Errorf("%d: reference without scenario", i+1)
			}
			start = 0
			refs = strings.Split(strings.TrimSpace(line[1:]), ",")
		case isScenario:
			if err := checkReferences(refs, tests, covered); err != nil {
				return 0, fmt.Errorf("%d: %w", i+1, err)
			}
			refs = nil
			count++
			start, step = i+1, 0
		default:
			if start != 0 && step < len(steps) && strings.HasPrefix(line, steps[step]+" ") {
				step++
			}
		}
	}

	if len(refs) > 0 {
		return 0, fmt.Errorf(" dangling test reference")
	}

	if count == 0 {
		return 0, fmt.Errorf(" no scenarios")
	}

	if step < len(steps) {
		return 0, fmt.Errorf("%d: missing %s", start, steps[step])
	}

	return count, nil
}

func checkReferences(refs []string, tests map[string]string, covered map[string]bool) error {
	if len(refs) == 0 {
		return fmt.Errorf("scenario needs a test reference")
	}

	for _, ref := range refs {
		name := strings.TrimSpace(ref)
		if _, ok := tests[name]; !ok {
			return fmt.Errorf("unknown test %q", name)
		}

		covered[name] = true
	}

	return nil
}
