package store

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestQueriesNameTheirColumns protects older releases that open a newer database after an additive upgrade: a query that reads every column, or an insert that fills columns by position, would break once a later schema adds a column, so every query names its columns.
func TestQueriesNameTheirColumns(t *testing.T) {
	positional := regexp.MustCompile(`(?i)SELECT\s+(\w+\.)?\*|INSERT\s+(OR\s+\w+\s+)?INTO\s+\w+\s+(VALUES|SELECT)`)
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for index, line := range strings.Split(string(content), "\n") {
			if positional.MatchString(line) {
				t.Errorf("%s:%d: name the columns: %s", path, index+1, strings.TrimSpace(line))
			}
		}
	}
}
