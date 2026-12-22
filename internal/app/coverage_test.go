package app

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/cli"
	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/models"
)

// helpCorpus is every text the CLI prints as help: the overview, each command's help, each topic and each command's JSON fields.
func helpCorpus() string {
	texts := []string{overview}
	for _, candidate := range commandTable {
		texts = append(texts, candidate.Help)
	}
	for _, topic := range helpTopics {
		texts = append(texts, topic.Text)
	}
	for _, result := range jsonResults {
		texts = append(texts, result.Fields)
	}
	return strings.Join(texts, "\n")
}

// TestHelpCoverage fails when a fact the reference documents has no home in the CLI: every public command, flag, setting key, record field, environment variable that the config, app, use case and doctor packages read, exit code and JSON result must be printable by uio itself. The overview must also fit on one screen (at most 40 lines).
func TestHelpCoverage(t *testing.T) {
	corpus := helpCorpus()
	if lines := strings.Count(strings.TrimRight(overview, "\n"), "\n") + 1; lines > 40 {
		t.Errorf("overview has %d lines, want at most 40:\n%s", lines, overview)
	}
	for _, candidate := range commandTable {
		if candidate.Hidden {
			if strings.Contains(overview, "uio "+candidate.Name) || strings.Contains(overview, "  "+candidate.Name+" ") || strings.Contains(overview, "| "+candidate.Name) {
				t.Errorf("the overview must not list hidden command %s", candidate.Name)
			}
			continue
		}
		if !candidate.Implicit && !strings.Contains(overview, "uio "+candidate.Name) && !strings.Contains(overview, "| "+candidate.Name) && !strings.Contains(overview, " "+candidate.Name+" ") && !strings.Contains(overview, "  "+candidate.Name+"\n") {
			t.Errorf("the overview does not name the %s command", candidate.Name)
		}
		if slices.Contains(candidate.Flags, "--json") {
			if _, ok := jsonResults[candidate.Name]; !ok {
				t.Errorf("uio %s accepts --json but uio help json does not describe it", candidate.Name)
			}
		}
	}
	for name := range jsonResults {
		if command := findCommand(commandTable, name); command == nil || command.Hidden || !slices.Contains(command.Flags, "--json") {
			t.Errorf("uio help json describes %s, which is not a public command accepting --json", name)
		}
	}
	for _, flag := range cli.Flags {
		if !strings.Contains(corpus, flag.Names[0]) {
			t.Errorf("no help text mentions %s", flag.Names[0])
		}
	}
	if promptCommand := findCommand(commandTable, "prompt"); promptCommand != nil {
		for _, flagName := range promptCommand.Flags {
			if !strings.Contains(promptCommand.Help, flagName) {
				t.Errorf("prompt help does not list prompt flag %s", flagName)
			}
		}
	}
	for _, entry := range models.Registry(defaultCatalog()) {
		if !catalogKey(entry.Key) && entry.Summary == "" {
			t.Errorf("setting %s has no summary for uio settings describe", entry.Key)
		}
	}
	for _, entry := range config.RecordFields() {
		if entry.Summary == "" {
			t.Errorf("record field %s has no summary for uio settings get", entry.Key)
		}
	}
	environment := findTopic("environment").Text
	for _, name := range environmentVariables(t) {
		if !strings.Contains(environment, name) {
			t.Errorf("uio help environment does not mention %s", name)
		}
	}
	exitCodes := findTopic("exit-codes").Text
	for _, code := range exitCodeValues(t) {
		if !regexp.MustCompile("(?m)^  " + code + " ").MatchString(exitCodes) {
			t.Errorf("uio help exit-codes does not explain exit code %s", code)
		}
	}
}

// environmentNamePattern matches the variable names uio reads: its own UIO_ variables, the XDG bases and provider API keys.
var environmentNamePattern = regexp.MustCompile(`^(UIO_[A-Z0-9_]+|XDG_[A-Z_]+|[A-Z]+_API_KEY)$`)

// environmentVariables collects the environment variable names written as string literals in the non-test sources of the config, app and use case packages. UIO_TEST_ variables are hooks for the test suite, not user settings, so they are left out.
func environmentVariables(t *testing.T) []string {
	t.Helper()
	var names []string
	for _, directory := range []string{"../config", ".", "../usecase", "../doctor"} {
		files, err := filepath.Glob(filepath.Join(directory, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range files {
			if strings.HasSuffix(path, "_test.go") {
				continue
			}
			parsed, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			ast.Inspect(parsed, func(node ast.Node) bool {
				literal, ok := node.(*ast.BasicLit)
				if !ok || literal.Kind != token.STRING {
					return true
				}
				value, err := strconv.Unquote(literal.Value)
				if err == nil && environmentNamePattern.MatchString(value) && !strings.HasPrefix(value, "UIO_TEST_") && !slices.Contains(names, value) {
					names = append(names, value)
				}
				return true
			})
		}
	}
	if len(names) < 10 {
		t.Fatalf("found only %v; the source scan no longer sees the environment variables", names)
	}
	return names
}

// exitCodeValues reads the values of the Exit constants in internal/core/values.go.
func exitCodeValues(t *testing.T) []string {
	t.Helper()
	source, err := os.ReadFile(filepath.Join("..", "core", "ending.go"))
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := parser.ParseFile(token.NewFileSet(), "ending.go", source, 0)
	if err != nil {
		t.Fatal(err)
	}
	var codes []string
	ast.Inspect(parsed, func(node ast.Node) bool {
		spec, ok := node.(*ast.ValueSpec)
		if !ok || len(spec.Names) != 1 || !strings.HasPrefix(spec.Names[0].Name, "Exit") || len(spec.Values) != 1 {
			return true
		}
		if literal, ok := spec.Values[0].(*ast.BasicLit); ok {
			codes = append(codes, literal.Value)
		}
		return true
	})
	if len(codes) < 8 {
		t.Fatalf("found only exit codes %v", codes)
	}
	return codes
}
