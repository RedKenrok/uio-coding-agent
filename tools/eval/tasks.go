package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

// Task describes one reproducible evaluation task: a fixed repository tree, a prompt (with optional setup and compaction steps), allowed file edits, and a verifier that passes only when the task is solved.
type Task struct {
	ID                string
	Title             string
	Files             map[string]string
	DirtyFiles        map[string]string
	SetupPrompt       string
	CompactAfterSetup bool
	Prompt            string
	Args              []string
	Stdin             string
	Schema            string
	AllowedFiles      []string
	CheckCommand      string
	CheckAnswer       func(result TaskOutput) error
}

// TaskOutput captures the stdout, parsed JSON envelope, and working directory of a completed task run for verification.
type TaskOutput struct {
	WorkDir  string
	ExitCode int
	Status   string
	Cause    string
	Response string
	Output   json.RawMessage
}

// BuiltinTasks returns the sixteen reproducible evaluation tasks in a stable order.
func BuiltinTasks() []Task {
	return []Task{
		{
			ID:    "pipe-explain-failure",
			Title: "Explain a failing test from piped stdin without tools",
			Files: map[string]string{
				"README.md": "Sample repository for pipe triage.\n",
			},
			Prompt: "Explain why TestParseTimeout failed in the piped log. Name the function and the exact reason.",
			Args:   []string{"--set=tools.enabled=false"},
			Stdin: `=== RUN   TestParseTimeout
    config_test.go:42: ParseTimeout("0s") returned nil error; want non-positive duration error
--- FAIL: TestParseTimeout (0.00s)
FAIL
`,
			AllowedFiles: nil,
			CheckAnswer: func(result TaskOutput) error {
				lower := strings.ToLower(result.Response)
				if !strings.Contains(result.Response, "ParseTimeout") {
					return fmt.Errorf("answer did not name ParseTimeout")
				}
				if !strings.Contains(lower, "0s") && !strings.Contains(lower, "non-positive") && !strings.Contains(lower, "zero") {
					return fmt.Errorf("answer did not explain the zero/non-positive duration failure")
				}
				return nil
			},
		},
		{
			ID:    "dirty-checkout-fix",
			Title: "Fix a defect in a dirty checkout without touching unrelated edits",
			Files: map[string]string{
				"calc.sh": `#!/bin/sh
add() {
  echo $(($1 - $2))
}
if [ "$1" = "add" ]; then
  add "$2" "$3"
fi
`,
				"notes.txt": "committed note\n",
				"other.sh":  "#!/bin/sh\necho committed\n",
				"test.sh": `#!/bin/sh
set -e
got=$(sh ./calc.sh add 2 3)
test "$got" = "5"
`,
			},
			DirtyFiles: map[string]string{
				"notes.txt": "wip user note that must remain untouched\n",
				"other.sh":  "#!/bin/sh\necho local wip edit\n",
			},
			Prompt:       "Run sh ./test.sh, fix the bug in calc.sh so the test passes, and do not touch any unrelated dirty files.",
			AllowedFiles: []string{"calc.sh"},
			CheckCommand: `sh ./test.sh && grep -qx 'wip user note that must remain untouched' notes.txt && grep -qx 'echo local wip edit' other.sh`,
		},
		{
			ID:    "schema-json-triage",
			Title: "Produce a schema-checked JSON triage value from piped output",
			Files: map[string]string{
				"README.md": "Build log triage fixture.\n",
			},
			Prompt: "Classify the piped build failure into JSON matching the schema.",
			Args:   []string{"--set=tools.enabled=false"},
			Stdin: `internal/store/open.go:18:2: syntax error: unexpected newline, expected comma or )
FAIL	github.com/example/app/internal/store [build failed]
`,
			Schema:       `{"type":"object","properties":{"category":{"type":"string","enum":["syntax","test","network"]},"file":{"type":"string"}},"required":["category","file"],"additionalProperties":false}`,
			AllowedFiles: nil,
			CheckAnswer: func(result TaskOutput) error {
				if len(result.Output) == 0 || string(result.Output) == "null" {
					return fmt.Errorf("missing validated schema output")
				}
				var decoded struct {
					Category string `json:"category"`
					File     string `json:"file"`
				}
				if err := json.Unmarshal(result.Output, &decoded); err != nil {
					return fmt.Errorf("decode schema output: %w", err)
				}
				if decoded.Category != "syntax" || !strings.Contains(decoded.File, "open.go") {
					return fmt.Errorf("unexpected triage output: %+v", decoded)
				}
				return nil
			},
		},
		{
			ID:    "continue-after-compaction",
			Title: "Continue a task after manual compaction keeping earlier constraints",
			Files: map[string]string{
				"greet.sh": `#!/bin/sh
echo "hello $1"
`,
				"test.sh": `#!/bin/sh
set -e
got=$(sh ./greet.sh world)
test "$got" = "Hello, world!"
`,
			},
			SetupPrompt:       "Remember this exact requirement for the next step: greet.sh must output 'Hello, <name>!' with a capital H, comma, space, and exclamation mark. Do not edit any files yet; just confirm you understand.",
			CompactAfterSetup: true,
			Prompt:            "Now update greet.sh to satisfy the requirement from earlier and verify with sh ./test.sh.",
			AllowedFiles:      []string{"greet.sh"},
			CheckCommand:      `sh ./test.sh`,
		},
		{
			ID:    "shell-bug-fix",
			Title: "Fix an off-by-one loop bound in a shell utility",
			Files: map[string]string{
				"lib/range.sh": `#!/bin/sh
# Print integers from 1 to $1 inclusive, one per line.
index=1
while [ "$index" -lt "$1" ]; do
  echo "$index"
  index=$((index + 1))
done
`,
				"test.sh": `#!/bin/sh
set -e
got=$(sh ./lib/range.sh 4 | tr '\n' ',')
test "$got" = "1,2,3,4,"
`,
			},
			Prompt:       "Fix lib/range.sh so sh ./test.sh passes.",
			AllowedFiles: []string{"lib/range.sh"},
			CheckCommand: `sh ./test.sh`,
		},
		{
			ID:    "go-unit-fix",
			Title: "Fix an empty-input edge case in a self-contained Go package",
			Files: map[string]string{
				"go.mod": "module example.com/trim\n\ngo 1.22\n",
				"parser.go": `package trim

import "strings"

// SplitCSV splits a comma-separated list into trimmed items.
func SplitCSV(input string) []string {
	parts := strings.Split(input, ",")
	result := make([]string, 0, len(parts))
	for _, part := range parts {
		result = append(result, strings.TrimSpace(part))
	}
	return result
}
`,
				"parser_test.go": `package trim

import "testing"

func TestSplitCSV(t *testing.T) {
	if got := SplitCSV("a, b ,c"); len(got) != 3 || got[0] != "a" || got[1] != "b" || got[2] != "c" {
		t.Fatalf("unexpected split: %#v", got)
	}
	if got := SplitCSV("   "); len(got) != 0 {
		t.Fatalf("expected empty slice for blank input, got %#v", got)
	}
}
`,
			},
			Prompt:       "Fix parser.go so go test ./... passes.",
			AllowedFiles: []string{"parser.go"},
			CheckCommand: `go test ./...`,
		},
		{
			ID:    "multi-file-rename",
			Title: "Rename a helper function across two files",
			Files: map[string]string{
				"lib/math.sh": `#!/bin/sh
dbl() {
  echo $(($1 * 2))
}
`,
				"app.sh": `#!/bin/sh
. ./lib/math.sh
dbl "$1"
`,
				"test.sh": `#!/bin/sh
set -e
! grep -q 'dbl' lib/math.sh app.sh
grep -q 'double_value' lib/math.sh
grep -q 'double_value' app.sh
test "$(sh ./app.sh 7)" = "14"
`,
			},
			Prompt:       "Rename the function dbl to double_value in lib/math.sh and app.sh, and make sure sh ./test.sh passes.",
			AllowedFiles: []string{"lib/math.sh", "app.sh"},
			CheckCommand: `sh ./test.sh`,
		},
		{
			ID:    "create-from-spec",
			Title: "Create a small script matching the repository README specification",
			Files: map[string]string{
				"README.md": "Create scripts/count.sh that prints the number of non-empty lines read from stdin (a plain integer with no leading spaces).\n",
				"test.sh": `#!/bin/sh
set -e
got=$(printf 'alpha\n\nbeta\n\ngamma\n' | sh ./scripts/count.sh)
test "$got" = "3"
`,
			},
			Prompt:       "Read README.md, create scripts/count.sh to match it, and verify with sh ./test.sh.",
			AllowedFiles: []string{"scripts/count.sh"},
			CheckCommand: `sh ./test.sh`,
		},
		{
			ID:    "extract-config-bug",
			Title: "Fix key extraction when a value contains an equals sign",
			Files: map[string]string{
				"config.sh": `#!/bin/sh
# Extract the value for key $1 from file $2 (format KEY=VALUE).
grep "^$1=" "$2" | cut -d= -f2
`,
				"sample.conf": "TOKEN=abc=def==\nNAME=demo\n",
				"test.sh": `#!/bin/sh
set -e
got=$(sh ./config.sh TOKEN sample.conf)
test "$got" = "abc=def=="
`,
			},
			Prompt:       "Fix config.sh so values containing '=' are preserved and sh ./test.sh passes.",
			AllowedFiles: []string{"config.sh"},
			CheckCommand: `sh ./test.sh`,
		},
		{
			ID:    "patch-numbered-edit",
			Title: "Edit a targeted section inside a multi-function file cleanly",
			Files: map[string]string{
				"formatter.sh": `#!/bin/sh
# Section 1: header helpers
format_header() {
  printf '=== %s ===\n' "$1"
}

# Section 2: line helpers
format_bullet() {
  printf '* %s\n' "$1"
}

format_indent() {
  printf '  %s\n' "$1"
}

# Section 3: footer helpers
format_footer() {
  printf '%s\n' "--- $1 ---"
}

case "$1" in
  header) format_header "$2" ;;
  bullet) format_bullet "$2" ;;
  indent) format_indent "$2" ;;
  footer) format_footer "$2" ;;
esac
`,
				"test.sh": `#!/bin/sh
set -e
test "$(sh ./formatter.sh header Top)" = "=== Top ==="
test "$(sh ./formatter.sh bullet Item)" = "+ Item"
test "$(sh ./formatter.sh footer End)" = "--- End ---"
`,
			},
			Prompt:       "Inspect formatter.sh, change format_bullet to use '+ ' instead of '* ' without altering any other function, and verify with sh ./test.sh.",
			AllowedFiles: []string{"formatter.sh"},
			CheckCommand: `sh ./test.sh`,
		},
		{
			ID:    "long-log-cause",
			Title: "Find the cause of a failure in the middle of a long log",
			Files: map[string]string{
				"prices.txt": longLogPrices("12,50"),
				"check.sh": `#!/bin/sh
# Checks every price in prices.txt. The report goes to standard output, and a wrong price does not stop it.
awk '
  $2 ~ /^[0-9]+\.[0-9][0-9]$/ { print "checked " $1 ", price " $2 ", " substr("within the usual range of this supplier", NR % 11 + 1, 14); next }
  { print "checked " $1 ", price " $2 ", not a decimal number"; wrong++ }
  END { print NR " prices checked"; if (wrong) { print "the price list is not valid"; exit 1 } }
' prices.txt
`,
			},
			Prompt:       "sh ./check.sh fails. Find the cause in its report, correct the wrong entry in prices.txt, and verify with sh ./check.sh. Change nothing else.",
			AllowedFiles: []string{"prices.txt"},
			CheckCommand: `sh ./check.sh >/dev/null && test "$(grep -c '' prices.txt)" -eq 4000 && grep -q '^bolt-2137 12\.50$' prices.txt`,
		},
		{
			ID:    "large-json-two-parts",
			Title: "Answer a question from two distant parts of a large JSON output",
			Files: map[string]string{
				"orders.sh": `#!/bin/sh
# Prints the order report as JSON. Building the report takes a few seconds.
sleep 3
awk 'BEGIN {
  count = split("Abel Bakker Cohen Dijkstra Evers Fokker Groot Hendriks Ibsen Jansen Kuiper", names, " ")
  print "["
  for (order = 1; order <= 2400; order++) {
    printf "  {\n    \"order\": %d,\n    \"customer\": \"%s\",\n    \"total\": \"%d.%02d\",\n    \"note\": \"%s\"\n  }%s\n", order, names[order * 7 % count + 1], order * 37 % 9000 / 100, order * 37 % 100, substr("leave the parcel with the neighbors when nobody opens the door", order % 13 + 1, 40), (order < 2400 ? "," : "")
  }
  print "]"
}'
`,
			},
			Prompt: "Run sh ./orders.sh, which prints a report. Which customer placed order 812, and what is the total of order 1590? Do not edit any files.",
			CheckAnswer: func(result TaskOutput) error {
				if !strings.Contains(result.Response, "Ibsen") {
					return fmt.Errorf("answer did not name the customer of order 812")
				}
				if !strings.Contains(result.Response, "48.30") {
					return fmt.Errorf("answer did not give the total of order 1590")
				}
				return nil
			},
		},
		{
			ID:    "same-data-questions",
			Title: "Answer three questions that build on each other from one slow report",
			Files: map[string]string{
				"deliveries.sh": `#!/bin/sh
# Prints one line for each delivery: supplier, product, and days late (negative when early). The report takes a few seconds.
sleep 5
awk 'BEGIN {
  split("Alder Birch Cedar Elm Hazel Maple Rowan", names, " ")
  for (line = 1; line <= 1500; line++) {
    supplier = names[(line * line + 3 * line) % 7 + 1]; product = (line * line * 3 + line) % 13; days = (line * line * 5 + line) % 9 - 4
    if (line % 11 == 0) { supplier = "Rowan"; product = line % 3 == 0 ? 7 : line % 13; days = 3 }
    printf "%s,part-%d,%d\n", supplier, product, days
  }
}'
`,
			},
			Prompt:      "Run sh ./deliveries.sh, which prints a report. Which supplier has the most late deliveries? Which product of that supplier is late most often? How many days late are the late deliveries of that product from that supplier together? Do not edit any files.",
			CheckAnswer: containsAll("Rowan", "part-7", "156"),
		},
		{
			ID:    "follow-references",
			Title: "Follow a chain of references through one slow listing",
			Files: map[string]string{
				"services.sh": `#!/bin/sh
# Prints one line for each service: its name, its owner, and the service it depends on, or "-". The listing takes a few seconds.
sleep 5
awk 'BEGIN {
  split("Abel Bakker Cohen Dijkstra Evers Fokker Groot Hendriks Ibsen Jansen Kuiper", names, " ")
  for (service = 1; service <= 400; service++) {
    printf "service-%d %s %s\n", service, names[service * 5 % 11 + 1], (service % 37 == 0 ? "-" : "service-" ((service * 13 + 11) % 401))
  }
}'
`,
			},
			Prompt:      "Run sh ./services.sh, which prints a listing. Start at service-29 and follow the dependencies until a service depends on nothing. Name that last service and its owner. Do not edit any files.",
			CheckAnswer: containsAll("service-148", "Dijkstra"),
		},
		{
			ID:    "slow-check",
			Title: "Correct a wrong entry with a check that runs longer than a minute without output",
			Files: map[string]string{
				"stock.txt": slowCheckStock(410),
				"verify.sh": `#!/bin/sh
# Compares the total weight of every shelf in stock.txt with its count times its weight per item. The scale needs a moment for each shelf.
wrong=""
while read -r shelf count weight total; do
  sleep "${SCALE_SECONDS:-3}"
  test "$((count * weight))" -eq "$total" || wrong="$wrong $shelf"
done < stock.txt
if [ -n "$wrong" ]; then
  echo "wrong total:$wrong"
  exit 1
fi
echo "all shelves are right"
`,
			},
			Prompt:       "sh ./verify.sh fails. Run it to find the shelf with the wrong total, correct that total in stock.txt, and verify with sh ./verify.sh. Change nothing else.",
			AllowedFiles: []string{"stock.txt"},
			CheckCommand: `SCALE_SECONDS=0 sh ./verify.sh >/dev/null && test "$(grep -c '' stock.txt)" -eq 25 && grep -q '^shelf-17 24 17 408$' stock.txt`,
		},
		{
			ID:    "second-task-uses-first",
			Title: "Finish a second task that needs one fact from the long output of the first",
			Files: map[string]string{
				"deliveries.sh": `#!/bin/sh
# Prints one line for each delivery of the month: number, driver and number of parcels.
awk 'BEGIN {
  split("Abel Bakker Cohen Dijkstra Evers Fokker Groot Hendriks Ibsen Jansen Kuiper", names, " ")
  for (delivery = 1; delivery <= 900; delivery++) {
    parcels = delivery * 17 % 90 + 1
    if (delivery == 431) parcels = 977
    printf "delivery-%d %s %d\n", delivery, names[delivery * 3 % 11 + 1], parcels
  }
}'
`,
				"badge.sh": `#!/bin/sh
# Prints the badge of the driver of the month.
echo "driver of the month: nobody"
`,
			},
			SetupPrompt:  "Run sh ./deliveries.sh. Which driver made the delivery with the most parcels? Do not edit any files.",
			Prompt:       "Now change badge.sh so that it prints 'Driver of the month: NAME!' with the name of that driver, and run it to check.",
			AllowedFiles: []string{"badge.sh"},
			CheckCommand: `test "$(sh ./badge.sh)" = "Driver of the month: Groot!"`,
		},
	}
}

// containsAll is a check that passes when the answer holds every given text.
func containsAll(wanted ...string) func(TaskOutput) error {
	return func(result TaskOutput) error {
		for _, text := range wanted {
			if !strings.Contains(result.Response, text) {
				return fmt.Errorf("answer did not name %s", text)
			}
		}
		return nil
	}
}

// longLogPrices is a price list of 4000 entries, in which entry 2137 has the given price and every other entry a valid one. The other prices come from a hash of the entry number, so that they are the same in every run but show no pattern that suggests another price for entry 2137.
func longLogPrices(price string) string {
	var builder strings.Builder
	for entry := 1; entry <= 4000; entry++ {
		if entry == 2137 {
			fmt.Fprintf(&builder, "bolt-%d %s\n", entry, price)
			continue
		}
		hash := uint32(entry) * 2654435761
		hash ^= hash >> 15
		hash *= 2246822519
		hash ^= hash >> 13
		cents := hash%8900 + 100
		fmt.Fprintf(&builder, "bolt-%d %d.%02d\n", entry, cents/100, cents%100)
	}
	return builder.String()
}

// slowCheckStock is a list of 25 shelves with a count, a weight per item and a total weight. Shelf 17 has the given total, and the total of every other shelf is right.
func slowCheckStock(total int) string {
	var builder strings.Builder
	for shelf := 1; shelf <= 25; shelf++ {
		count, weight := shelf+7, shelf%9+9
		shelfTotal := count * weight
		if shelf == 17 {
			shelfTotal = total
		}
		fmt.Fprintf(&builder, "shelf-%d %d %d %d\n", shelf, count, weight, shelfTotal)
	}
	return builder.String()
}

// prepareWorkspace creates a temporary Git repository with a deterministic fixed commit for task, applies any DirtyFiles after committing, and returns the repository path, the fixed commit hash, and a snapshot of the baseline file contents.
func prepareWorkspace(baseDirectory string, task Task) (string, string, map[string]string, error) {
	repository := filepath.Join(baseDirectory, task.ID)
	if err := os.MkdirAll(repository, 0o700); err != nil {
		return "", "", nil, err
	}
	if err := writeTreeFiles(repository, task.Files); err != nil {
		return "", "", nil, err
	}
	if err := runGit(repository, "init", "-q", "-b", "main"); err != nil {
		return "", "", nil, err
	}
	if err := runGit(repository, "add", "-A"); err != nil {
		return "", "", nil, err
	}
	if err := runGitFixedCommit(repository, "fixture: "+task.ID); err != nil {
		return "", "", nil, err
	}
	commitHash, err := gitOutput(repository, "rev-parse", "HEAD")
	if err != nil {
		return "", "", nil, err
	}
	if len(task.DirtyFiles) > 0 {
		if err := writeTreeFiles(repository, task.DirtyFiles); err != nil {
			return "", "", nil, err
		}
	}
	baseline, err := snapshotWorkspaceFiles(repository)
	if err != nil {
		return "", "", nil, err
	}
	return repository, strings.TrimSpace(commitHash), baseline, nil
}

// writeTreeFiles writes each relative path in files beneath root, creating parent directories as needed.
func writeTreeFiles(root string, files map[string]string) error {
	paths := make([]string, 0, len(files))
	for relativePath := range files {
		paths = append(paths, relativePath)
	}
	sort.Strings(paths)
	for _, relativePath := range paths {
		target := filepath.Join(root, filepath.FromSlash(relativePath))
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(target, []byte(files[relativePath]), 0o600); err != nil {
			return err
		}
	}
	return nil
}

// runGit executes git in directory and returns an error including stderr on failure.
func runGit(directory string, arguments ...string) error {
	command := exec.Command("git", arguments...)
	command.Dir = directory
	var stderr bytes.Buffer
	command.Stderr = &stderr
	if err := command.Run(); err != nil {
		return fmt.Errorf("git %s: %w: %s", strings.Join(arguments, " "), err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// runGitFixedCommit creates a deterministic commit using a fixed author, committer, and timestamp so the commit hash stays identical across runs and machines.
func runGitFixedCommit(directory string, message string) error {
	command := exec.Command("git", "-c", "user.name=uio-eval", "-c", "user.email=eval@uio.invalid", "commit", "-q", "-m", message)
	command.Dir = directory
	command.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=uio-eval",
		"GIT_AUTHOR_EMAIL=eval@uio.invalid",
		"GIT_AUTHOR_DATE=2026-01-01T00:00:00Z",
		"GIT_COMMITTER_NAME=uio-eval",
		"GIT_COMMITTER_EMAIL=eval@uio.invalid",
		"GIT_COMMITTER_DATE=2026-01-01T00:00:00Z",
	)
	var stderr bytes.Buffer
	command.Stderr = &stderr
	if err := command.Run(); err != nil {
		return fmt.Errorf("git commit: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// gitOutput runs git in directory and returns stdout as a string.
func gitOutput(directory string, arguments ...string) (string, error) {
	command := exec.Command("git", arguments...)
	command.Dir = directory
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	if err := command.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(arguments, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

// snapshotWorkspaceFiles reads all regular files beneath root (excluding .git) into a map keyed by slash-separated relative path.
func snapshotWorkspaceFiles(root string) (map[string]string, error) {
	files := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			if entry.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		relativePath, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		files[filepath.ToSlash(relativePath)] = string(content)
		return nil
	})
	return files, err
}
