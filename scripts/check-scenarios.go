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

	tests, err := listTests("")
	if err != nil {
		log.Fatal(err)
	}

	if *isIntegration {
		checkScenarios("integration", ".", tests)

		return
	}

	checkScenarios("unit", "tests", tests)

	tagged, err := listTests("integration")
	if err != nil {
		log.Fatal(err)
	}

	for _, name := range slices.Sorted(maps.Keys(tests)) {
		if tagged[name] != tests[name] {
			log.Fatalf("integration build lost %s in %s", name, tests[name])
		}

		delete(tagged, name)
	}

	checkScenarios("postgres", filepath.Join("tests", "integration"), tagged)
}

func checkScenarios(group, root string, tests map[string]string) {
	covered := make(map[string]bool)
	var count int

	postgres := filepath.Join("tests", "integration")
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if d.IsDir() {
			if path != root && (path == postgres || root == postgres) {
				return filepath.SkipDir
			}

			return nil
		}

		if root == "." && filepath.Dir(path) == root {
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
		log.Fatalf("%s: missing scenarios for %s", group, strings.Join(missing, ", "))
	}

	fmt.Printf("%s: %d tests linked to %d scenarios\n", group, len(tests), count)
}

func listTests(tags string) (map[string]string, error) {
	cmd := exec.Command("go", "test", "-tags="+tags, "-json", "-list", "^Test", "./...")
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
	lines := strings.Split(data, "\n")
	var (
		refs                  []string
		count, start, refLine int
	)

	for i, raw := range lines {
		line := strings.TrimSpace(raw)
		isReference := strings.HasPrefix(line, "# Test")
		isScenario := strings.HasPrefix(line, "Scenario:") || strings.HasPrefix(line, "Scenario Outline:")
		if !isReference && !isScenario {
			if start == 0 && len(line) != 0 && line[0] != '#' && !strings.HasPrefix(line, "Feature:") {
				return 0, fmt.Errorf("%d: expected a scenario", i+1)
			}

			continue
		}

		if start != 0 {
			if err := checkScenario(lines[start-1:i], start); err != nil {
				return 0, err
			}

			start = 0
		}

		if isReference {
			if len(refs) != 0 {
				return 0, fmt.Errorf("%d: reference without scenario", refLine)
			}

			refs = strings.Split(line[1:], ",")
			refLine = i + 1

			continue
		}

		if err := checkReferences(refs, tests, covered); err != nil {
			return 0, fmt.Errorf("%d: %w", i+1, err)
		}

		refs = nil
		count++
		start = i + 1
	}

	if len(refs) != 0 {
		return 0, fmt.Errorf("%d: dangling test reference", refLine)
	}

	if start == 0 {
		return 0, fmt.Errorf("1: no scenarios")
	}

	if err := checkScenario(lines[start-1:], start); err != nil {
		return 0, err
	}

	return count, nil
}

func checkScenario(lines []string, start int) error {
	kind, title, _ := strings.Cut(strings.TrimSpace(lines[0]), ":")
	if len(strings.TrimSpace(title)) == 0 {
		return fmt.Errorf("%d: missing scenario title", start)
	}

	var placeholders map[string]struct{}

	if kind == "Scenario Outline" {
		placeholders = make(map[string]struct{})
		if err := collectPlaceholders(title, placeholders); err != nil {
			return fmt.Errorf("%d: %w", start, err)
		}
	}

	state := ""
	last := start
	for i, raw := range lines[1:] {
		line := strings.TrimSpace(raw)
		if len(line) == 0 || strings.HasPrefix(line, "#") {
			continue
		}

		n := start + i + 1
		if line == "Examples:" {
			if placeholders == nil || state != "Then" {
				return fmt.Errorf("%d: unexpected Examples", n)
			}

			return checkExamples(lines[i+2:], n, placeholders)
		}

		word, body, _ := strings.Cut(line, " ")
		if len(strings.TrimSpace(body)) == 0 {
			return fmt.Errorf("%d: expected step text", n)
		}

		switch word {
		case "Given":
			if len(state) != 0 {
				return fmt.Errorf("%d: unexpected Given after %s", n, state)
			}
		case "When":
			if state != "Given" && state != "Then" {
				return fmt.Errorf("%d: expected Given before When", n)
			}
		case "Then":
			if state != "When" {
				return fmt.Errorf("%d: expected When before Then", n)
			}
		case "And":
			if len(state) == 0 {
				return fmt.Errorf("%d: expected Given before And", n)
			}
		default:
			return fmt.Errorf("%d: unknown step %q", n, word)
		}

		if placeholders != nil {
			if err := collectPlaceholders(body, placeholders); err != nil {
				return fmt.Errorf("%d: %w", n, err)
			}
		}

		if word != "And" {
			state, last = word, n
		}
	}

	if state != "Then" {
		return fmt.Errorf("%d: incomplete scenario, expected Given, When and Then", last)
	}

	if placeholders != nil {
		return fmt.Errorf("%d: missing Examples", start)
	}

	return nil
}

func collectPlaceholders(text string, names map[string]struct{}) error {
	for {
		_, tail, ok := strings.Cut(text, "<")
		if !ok {
			return nil
		}

		if len(tail) > 0 && strings.ContainsRune(" =<>", rune(tail[0])) {
			text = tail

			continue
		}

		name, rest, ok := strings.Cut(tail, ">")
		if !ok || len(name) == 0 || strings.Contains(name, "<") || strings.HasPrefix(rest, ">") {
			return fmt.Errorf("invalid placeholder near <%s", tail)
		}

		names[name] = struct{}{}
		text = rest
	}
}

func checkExamples(lines []string, start int, names map[string]struct{}) error {
	var width, rows int

	for i, raw := range lines {
		line := strings.TrimSpace(raw)
		if len(line) == 0 || strings.HasPrefix(line, "#") {
			continue
		}

		n := start + i + 1
		if len(line) < 2 || line[0] != '|' || line[len(line)-1] != '|' {
			return fmt.Errorf("%d: expected an Examples table row", n)
		}

		cells := strings.Split(line[1:len(line)-1], "|")
		if width != 0 {
			if len(cells) != width {
				return fmt.Errorf("%d: expected %d columns, got %d", n, width, len(cells))
			}

			rows++

			continue
		}

		width = len(cells)
		for _, cell := range cells {
			name := strings.TrimSpace(cell)
			if _, ok := names[name]; !ok {
				return fmt.Errorf("%d: unknown or duplicate column %q", n, name)
			}

			delete(names, name)
		}

		if len(names) != 0 {
			return fmt.Errorf("%d: missing columns: %s", n, strings.Join(slices.Sorted(maps.Keys(names)), ", "))
		}
	}

	if width == 0 {
		return fmt.Errorf("%d: missing Examples header", start)
	}

	if rows == 0 {
		return fmt.Errorf("%d: missing Examples data", start)
	}

	return nil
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
