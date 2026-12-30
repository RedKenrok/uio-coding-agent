package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"
)

// cliOutput wraps single-build or two-build evaluation output for --json.
type cliOutput struct {
	Reports     []SuiteReport     `json:"reports"`
	Comparisons []ModelComparison `json:"comparisons,omitempty"`
}

// main runs the uio task evaluation suite against one or two uio binaries, or one binary with other settings, and one or more models.
func main() {
	binaryPath := flag.String("binary", "./bin/uio", "path to the baseline uio binary")
	comparePath := flag.String("compare", "", "optional path to a second uio binary to compare against -binary")
	compareSettings := flag.String("compare-set", "", "comma-separated KEY=VALUE settings for the second arm, such as tools.bash_session=false; without -compare it uses the same binary")
	modelsFlag := flag.String("model", "", "comma-separated list of models to evaluate (empty uses uio default)")
	tasksFlag := flag.String("tasks", "", "comma-separated list of task IDs to run (empty runs all tasks)")
	configHome := flag.String("config", "", "optional XDG_CONFIG_HOME directory for provider configuration")
	timeout := flag.Duration("timeout", 5*time.Minute, "timeout per task")
	historyDirectory := flag.String("history", "", "optional directory that receives the events of every conversation as JSON")
	jsonOutput := flag.Bool("json", false, "emit results as JSON")
	listOnly := flag.Bool("list", false, "list built-in tasks and exit")
	flag.Parse()

	tasks, err := selectTasks(*tasksFlag)
	if err != nil {
		fmt.Fprintf(os.Stderr, "eval: %v\n", err)
		os.Exit(2)
	}
	if *listOnly {
		for _, task := range tasks {
			fmt.Printf("%-26s %s\n", task.ID, task.Title)
		}
		return
	}

	if *compareSettings != "" && *comparePath == "" {
		*comparePath = *binaryPath
	}
	models := parseCSV(*modelsFlag)
	if len(models) == 0 {
		models = []string{""}
	}

	ctx := context.Background()
	var baselineReports []SuiteReport
	var candidateReports []SuiteReport
	var allReports []SuiteReport

	for _, model := range models {
		report, runErr := RunSuite(ctx, RunConfig{
			Binary:     *binaryPath,
			BuildLabel: "baseline",
			Model:      model,
			ConfigHome: *configHome,
			Timeout:    *timeout,
			Tasks:      tasks,

			HistoryDirectory: *historyDirectory,
		})
		if runErr != nil {
			fmt.Fprintf(os.Stderr, "eval baseline (%s): %v\n", model, runErr)
			os.Exit(1)
		}
		baselineReports = append(baselineReports, report)
		allReports = append(allReports, report)
		if *comparePath != "" {
			candidateReport, candErr := RunSuite(ctx, RunConfig{
				Binary:     *comparePath,
				BuildLabel: "candidate",
				Model:      model,
				ConfigHome: *configHome,
				Timeout:    *timeout,
				Tasks:      tasks,
				Settings:   parseCSV(*compareSettings),

				HistoryDirectory: *historyDirectory,
			})
			if candErr != nil {
				fmt.Fprintf(os.Stderr, "eval candidate (%s): %v\n", model, candErr)
				os.Exit(1)
			}
			candidateReports = append(candidateReports, candidateReport)
			allReports = append(allReports, candidateReport)
		}
	}

	var comparisons []ModelComparison
	if *comparePath != "" {
		comparisons = CompareReports(baselineReports, candidateReports)
	}

	if *jsonOutput {
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		if err := encoder.Encode(cliOutput{Reports: allReports, Comparisons: comparisons}); err != nil {
			fmt.Fprintf(os.Stderr, "eval: %v\n", err)
			os.Exit(1)
		}
		return
	}

	for index, report := range allReports {
		if index > 0 {
			fmt.Println()
		}
		fmt.Print(FormatReport(report))
	}
	if len(comparisons) > 0 {
		fmt.Println()
		fmt.Print(FormatComparison(comparisons))
	}
}

// selectTasks returns all built-in tasks when filter is empty, or the named subset in filter order.
func selectTasks(filter string) ([]Task, error) {
	all := BuiltinTasks()
	if strings.TrimSpace(filter) == "" {
		return all, nil
	}
	byID := map[string]Task{}
	for _, task := range all {
		byID[task.ID] = task
	}
	names := parseCSV(filter)
	selected := make([]Task, 0, len(names))
	for _, name := range names {
		task, ok := byID[name]
		if !ok {
			return nil, fmt.Errorf("unknown task %q", name)
		}
		selected = append(selected, task)
	}
	return selected, nil
}

// parseCSV splits a comma-separated flag value into trimmed non-empty items.
func parseCSV(value string) []string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	var items []string
	for _, part := range strings.Split(value, ",") {
		trimmed := strings.TrimSpace(part)
		if trimmed != "" {
			items = append(items, trimmed)
		}
	}
	return items
}
