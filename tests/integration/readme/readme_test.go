package readme_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func readme(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("../../../README.md")
	require.NoError(t, err)

	return string(data)
}

func TestReadmeExamples(t *testing.T) {
	blocks := regexp.MustCompile("(?ms)^```go\n(.*?)^```[ \t]*$").FindAllStringSubmatch(readme(t), -1)
	require.Greater(t, len(blocks), 4)
	dir := t.TempDir()
	write := func(name, source string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte(source), 0600))

		return path
	}
	compile := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "go", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GOWORK=off")
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)
	}

	for _, name := range []string{"go.mod", "go.sum"} {
		data, err := os.ReadFile(filepath.Join("..", name))
		require.NoError(t, err)
		write(name, string(data))
	}

	root, err := filepath.Abs("../../..")
	require.NoError(t, err)
	compile("mod", "edit", "-module=example.com/shop", "-replace=github.com/uchaloop/pgfx="+root)

	main := write("main.go", blocks[0][1])
	binary := filepath.Join(dir, "example")
	compile("build", "-mod=readonly", "-o", binary, main)

	write("main.go", blocks[1][1])
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "internal/product"), 0700))
	write("internal/product/fx.go", blocks[2][1])

	var source strings.Builder

	for _, block := range blocks[3 : len(blocks)-1] {
		source.WriteString(block[1])
		source.WriteByte('\n')
	}

	write("internal/product/repo.go", source.String())
	compile("build", "-mod=readonly", "-o", binary, ".")

	test := write("pool_test.go", blocks[len(blocks)-1][1])
	compile("test", "-c", "-mod=readonly", "-o", filepath.Join(dir, "pool.test"), test)
}

func TestReadmeLinks(t *testing.T) {

	text := regexp.MustCompile("(?ms)^```.*?^```[ \t]*$").ReplaceAllString(readme(t), "")
	text = regexp.MustCompile("`[^`\n]*`").ReplaceAllString(text, "")
	headings := regexp.MustCompile(`(?m)^#{1,6} (.+)$`)
	punctuation := regexp.MustCompile(`[^a-z0-9 _-]`)
	hasHeading := func(document, anchor string) bool {
		for _, heading := range headings.FindAllStringSubmatch(document, -1) {
			name := punctuation.ReplaceAllString(strings.ToLower(heading[1]), "")
			if strings.ReplaceAll(name, " ", "-") == anchor {
				return true
			}
		}

		return false
	}

	links := regexp.MustCompile(`(?:\]\(|<img\s+src=")([^")]+)`).FindAllStringSubmatch(text, -1)
	require.NotEmpty(t, links)
	for _, link := range links {
		target := link[1]
		if strings.Contains(target, "://") {
			continue
		}

		path, anchor, isFragment := strings.Cut(target, "#")
		if len(path) == 0 || path == "README.md" {
			require.True(t, isFragment && hasHeading(text, anchor), target)
			continue
		}

		require.True(t, filepath.IsLocal(path), target)
		file := filepath.Join("../../..", path)
		require.FileExists(t, file)
		if isFragment {
			data, err := os.ReadFile(file)
			require.NoError(t, err)
			require.True(t, hasHeading(string(data), anchor), target)
		}
	}
}
