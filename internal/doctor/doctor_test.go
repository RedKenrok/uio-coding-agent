package doctor

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/models"
	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/sandbox"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// TestDoctorPathProbes protects the classification of a location: accessible, wrong type, missing, a symlink and a dangling symlink, and a FIFO, which must not block the probe.
func TestDoctorPathProbes(t *testing.T) {
	root := t.TempDir()
	settings := filepath.Join(root, "config.toml")
	if err := os.WriteFile(settings, []byte("malformed secret config ["), 0600); err != nil {
		t.Fatal(err)
	}
	for _, testCase := range []struct {
		path      string
		directory bool
		want      string
	}{{root, true, "accessible"}, {settings, false, "accessible"}, {settings, true, "wrong_type"}, {root, false, "wrong_type"}, {filepath.Join(root, "missing"), true, "missing"}} {
		probe := probeDoctorPath(testCase.path, testCase.directory)
		if probe.State != testCase.want {
			t.Fatal(probe, testCase.want)
		}
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(settings, link); err != nil {
		t.Fatal(err)
	}
	if probe := probeDoctorPath(link, false); probe.State != "accessible" || probe.Resolved == "" {
		t.Fatal(probe)
	}
	if err := os.Remove(settings); err != nil {
		t.Fatal(err)
	}
	if probe := probeDoctorPath(link, false); probe.State != "broken_link" {
		t.Fatal(probe)
	}
	fifo := filepath.Join(root, "fifo")
	if err := unix.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	if probe := probeDoctorPath(fifo, false); probe.State != "wrong_type" {
		t.Fatal(probe)
	}
}

// TestDoctorIndependentChecksAndSecretKey protects two properties of the report: each check is independent, so a bad global path does not hide the routing check, and a manual shell key appears only as a digest.
func TestDoctorIndependentChecksAndSecretKey(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", root)
	t.Setenv("UIO_SHELL_KEY", "private-manual-key")
	t.Setenv("UIO_PARENT", "")
	report := probeDoctor()
	if report.Paths.Folder.State != "missing" || report.Routing.Digest == nil || *report.Routing.Digest == "private-manual-key" || report.Routing.Mode != "manual" || len(report.Checks) != 9 {
		t.Fatal(report)
	}
	if _, err := os.Stat(filepath.Join(root, "uio")); !os.IsNotExist(err) {
		t.Fatal("doctor created paths", err)
	}
	t.Setenv("XDG_CONFIG_HOME", "relative")
	report = probeDoctor()
	if report.Status != "failed" || report.Routing.Digest == nil || len(report.Checks) != 9 {
		t.Fatal(report)
	}
}

// TestDoctorOIUDiscovery verifies that doctor reports missing, valid, and unsupported-version oiu discovery files in both JSON and text output.
func TestDoctorOIUDiscovery(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("UIO_SHELL_KEY", "doctor-oiu-key")
	t.Setenv("UIO_PARENT", "")
	for _, name := range []string{"OPENAI_API_KEY", "ANTHROPIC_API_KEY", "GEMINI_API_KEY", "OPENROUTER_API_KEY"} {
		t.Setenv(name, "")
	}

	// Missing discovery file is healthy and reported as not found.
	missingReport := probeDoctor()
	if missingReport.OIU.Found || missingReport.OIU.Endpoint != nil || missingReport.OIU.Error != nil {
		t.Fatalf("unexpected missing OIU report: %+v", missingReport.OIU)
	}
	if check := commandCheck(missingReport, "oiu_discovery"); check.Status != "ok" || check.Reason != "missing" {
		t.Fatalf("unexpected missing oiu_discovery check: %+v", check)
	}
	if !strings.Contains(Text(missingReport), "oiu: not found") {
		t.Fatalf("expected missing oiu line in doctor text:\n%s", Text(missingReport))
	}

	// Valid discovery file reports found and the Unix socket endpoint.
	endpointPath := filepath.Join(homeDir, "Library", "Application Support", "oiu", "endpoint.json")
	if err := os.MkdirAll(filepath.Dir(endpointPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(endpointPath, []byte(`{"version":1,"socket":"/tmp/doctor-oiu.sock","apis":["openai-chat"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	foundReport := probeDoctor()
	if !foundReport.OIU.Found || foundReport.OIU.Endpoint == nil || *foundReport.OIU.Endpoint != "unix:///tmp/doctor-oiu.sock" {
		t.Fatalf("unexpected found OIU report: %+v", foundReport.OIU)
	}
	if check := commandCheck(foundReport, "oiu_discovery"); check.Status != "ok" || check.Reason != "found" {
		t.Fatalf("unexpected found oiu_discovery check: %+v", check)
	}
	if foundReport.Model.Reason != "oiu discovery" {
		t.Fatalf("expected oiu discovery model reason, got %+v", foundReport.Model)
	}
	if !strings.Contains(Text(foundReport), "  oiu: found\n") {
		t.Fatalf("expected found oiu line in doctor text:\n%s", Text(foundReport))
	}

	// Unknown version fails the oiu_discovery check with a message naming the version.
	if err := os.WriteFile(endpointPath, []byte(`{"version":7,"socket":"/tmp/doctor-oiu.sock"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	badReport := probeDoctor()
	if badReport.Status != "failed" || badReport.OIU.Error == nil || !strings.Contains(*badReport.OIU.Error, "version 7") {
		t.Fatalf("expected failed report naming version 7, got status=%s oiu=%+v", badReport.Status, badReport.OIU)
	}
	if check := commandCheck(badReport, "oiu_discovery"); check.Status != "failed" || !strings.Contains(check.Remedy, "version 7") {
		t.Fatalf("unexpected invalid oiu_discovery check: %+v", check)
	}
}

// TestDoctorDirectoryPermissions protects the separate readable and searchable findings for a directory, because a directory can allow listing without traversal and the other way round.
func TestDoctorDirectoryPermissions(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission denial requires a nonprivileged user")
	}
	root := t.TempDir()
	directory := filepath.Join(root, "restricted")
	if err := os.Mkdir(directory, 0400); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(directory, 0700) })
	probe := probeDoctorPath(directory, true)
	if probe.State != "unreadable" || probe.Readable == nil || !*probe.Readable || probe.Searchable == nil || *probe.Searchable {
		t.Fatal("read-only directory was reported searchable", probe)
	}
	if err := os.Chmod(directory, 0100); err != nil {
		t.Fatal(err)
	}
	probe = probeDoctorPath(directory, true)
	if probe.State != "unreadable" || probe.Readable == nil || *probe.Readable {
		t.Fatal("search-only directory was reported readable", probe)
	}
}

// probeDoctor builds the report from the real routing evidence of the test process, with no data directory.
func probeDoctor() Report {
	evidence, err := procinfo.ProbeRouting()
	return Collect(evidence, err, "", load)
}

// load resolves settings like the app's loader, without showing settings warnings, which the tests do not read.
func load(settings config.Loaded, err error) (models.Catalog, error) {
	if err != nil {
		return models.Catalog{Loaded: settings}, err
	}
	return models.Load(settings)
}

// stubPath fills a fresh PATH directory with scripts that leave a marker when run, so a test can prove doctor only looked commands up.
func stubPath(t *testing.T, names ...string) (directory, marker string) {
	t.Helper()
	directory = t.TempDir()
	marker = filepath.Join(t.TempDir(), "executed")
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(directory, name), []byte("#!/bin/sh\n: > '"+marker+"'\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", directory)
	return directory, marker
}

// commandCheck returns the check with the given ID, or an empty check when the report has none.
func commandCheck(report Report, id string) Check {
	for _, check := range report.Checks {
		if check.ID == id {
			return check
		}
	}
	return Check{}
}

// TestDoctorBashCommands protects how missing executable hints are graded: optional ones stay ok, core and added ones warn, a missing bash fails, and the text report lists names alphabetically with the check's note. It also proves doctor never runs a command it looks up.
func TestDoctorBashCommands(t *testing.T) {
	core := append(slices.Clone(config.RequiredHints), config.CoreHints...)
	for _, testCase := range []struct {
		name    string
		onPath  []string
		added   []string
		builtin bool
		status  string
		reason  string
		missing string
	}{
		{"missing optional commands stay ok", core, nil, true, "ok", "found", ""},
		{"missing core command warns", slices.DeleteFunc(slices.Clone(core), func(name string) bool { return name == "sed" }), nil, true, "warning", "missing", "sed"},
		{"missing added command warns", core, []string{"gh"}, true, "warning", "missing", "gh"},
		{"missing bash fails", config.CoreHints, nil, true, "failed", "required_missing", ""},
		{"built-in commands off checks only bash and added ones", []string{"bash", "gh"}, []string{"gh"}, false, "ok", "found", ""},
	} {
		_, marker := stubPath(t, testCase.onPath...)
		loaded := config.Loaded{Settings: config.Defaults()}
		loaded.Tools.ExecutableHints, loaded.Tools.BuiltinHints = testCase.added, testCase.builtin
		var report Report
		collectCommands(&report, loaded)
		check := commandCheck(report, "bash_commands")
		if check.Status != testCase.status || check.Reason != testCase.reason || testCase.status == "ok" && check.Remedy != "" || testCase.status != "ok" && check.Remedy == "" {
			t.Errorf("%s: %+v", testCase.name, check)
		}
		// Both lists are alphabetical, and a check's note follows them as an indented line.
		text := commandsSection(report)
		var missing []string
		for _, line := range strings.Split(text, "\n") {
			for _, label := range []string{"  Found: ", "  Missing: "} {
				names, ok := strings.CutPrefix(line, label)
				if !ok {
					continue
				}
				if !slices.IsSorted(strings.Split(names, ", ")) {
					t.Errorf("%s: unsorted %s", testCase.name, line)
				}
				if label == "  Missing: " {
					missing = strings.Split(names, ", ")
				}
			}
		}
		if testCase.missing != "" && !slices.Contains(missing, testCase.missing) {
			t.Errorf("%s: %s", testCase.name, text)
		}
		if testCase.status != "ok" && !strings.Contains(text, "  "+check.Remedy+"\n") {
			t.Errorf("%s: note missing from %s", testCase.name, text)
		}
		for _, hinted := range report.Commands {
			if hinted.Source == config.HintProvided {
				t.Errorf("%s: doctor lists the provided command %s", testCase.name, hinted.Name)
			}
			onPath := slices.Contains(testCase.onPath, hinted.Name)
			if hinted.Found != onPath || hinted.Found != (hinted.Path != nil) {
				t.Errorf("%s: %+v", testCase.name, hinted)
			}
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatal("doctor executed a command", err)
		}
	}
}

// TestDoctorBashCommandsWithToolsDisabled protects the report for a configuration without tools: the command checks are ok with a "tools_disabled" reason and no command list is built.
func TestDoctorBashCommandsWithToolsDisabled(t *testing.T) {
	stubPath(t)
	loaded := config.Loaded{Settings: config.Defaults()}
	loaded.Tools.Enabled = false
	var report Report
	collectCommands(&report, loaded)
	if check := commandCheck(report, "bash_commands"); check.Status != "ok" || check.Reason != "tools_disabled" {
		t.Fatal(check)
	}
	if len(report.Commands) != 0 || commandsSection(report) != "Bash commands: not checked, tools are disabled\n" {
		t.Fatal(report.Commands, commandsSection(report))
	}
}

// TestDoctorReportsDeferredStorage protects the read-only storage check: an expired conversation larger than the automatic cleanup limit triggers a storage warning with its count and size, while a fresh data folder without a database stays clean without creating one.
func TestDoctorReportsDeferredStorage(t *testing.T) {
	emptyDirectory := t.TempDir()
	evidence, err := procinfo.ProbeRouting()
	clean := Collect(evidence, err, emptyDirectory, load)
	if clean.Storage == nil || clean.Storage.DeferredConversations != 0 || clean.Storage.DeferredBytes != 0 {
		t.Fatal(clean.Storage)
	}
	if check := commandCheck(clean, "storage"); check.Status != "ok" || check.Reason != "clean" {
		t.Fatal(check)
	}
	if _, statErr := os.Stat(filepath.Join(emptyDirectory, "uio.db")); !os.IsNotExist(statErr) {
		t.Fatal("doctor created uio.db", statErr)
	}

	dataDirectory, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(dataDirectory, 0700); err != nil {
		t.Fatal(err)
	}
	opened, err := store.Open(context.Background(), dataDirectory, store.Options{Processes: procinfo.System{}, Prompt: store.Prompt{System: "system", Tools: "[]"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = opened.DB.Exec(`INSERT INTO conversations(id,origin,created_at_ms,last_active_at_ms) VALUES ('large','new',1,1)`); err != nil {
		t.Fatal(err)
	}
	if _, err = opened.DB.Exec(`INSERT INTO runs(id,conversation_id,role,owner_boot_id,owner_pid,owner_start_us,provider,model,finished_at_ms,status) VALUES ('large-run','large','primary','prior-boot',42,1,'fake','echo',1,'completed')`); err != nil {
		t.Fatal(err)
	}
	payload := `{"instruction":"seed","text":"` + strings.Repeat("x", 9<<20) + `","cwd":"/tmp"}`
	if _, err = opened.DB.Exec(`INSERT INTO events(key,conversation_id,run_id,kind,created_at_ms,payload_json) VALUES (lower(hex(randomblob(16))),'large','large-run','user_message',1,?)`, payload); err != nil {
		t.Fatal(err)
	}
	if err = opened.Close(); err != nil {
		t.Fatal(err)
	}

	report := Collect(evidence, err, dataDirectory, load)
	if report.Storage == nil || report.Storage.DeferredConversations != 1 || report.Storage.DeferredBytes < 9<<20 {
		t.Fatalf("expected deferred storage in doctor report: %+v", report.Storage)
	}
	if check := commandCheck(report, "storage"); check.Status != "warning" || check.Reason != "cleanup_needed" || !strings.Contains(check.Remedy, "wait for uio cleanup") {
		t.Fatalf("expected storage warning check: %+v", check)
	}
	if text := Text(report); !strings.Contains(text, "Storage: 1 large conversation") || !strings.Contains(text, "wait for uio cleanup") {
		t.Fatalf("expected Storage line in doctor text:\n%s", text)
	}
}

// TestDoctorNamesFoldersLeftOut protects a user who once made the home folder writable: uio then does not follow links there, and doctor must name the toolchain folder that commands lost, also with a database from before the upgrade.
func TestDoctorNamesFoldersLeftOut(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home, dataDirectory := filepath.Join(base, "home"), filepath.Join(base, "data")
	for _, folder := range []string{home, dataDirectory, filepath.Join(base, "profile"), filepath.Join(base, "project")} {
		if err = os.MkdirAll(folder, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Chdir(filepath.Join(base, "project"))
	link := filepath.Join(home, ".nix-profile")
	if err = os.Symlink(filepath.Join(base, "profile"), link); err != nil {
		t.Fatal(err)
	}
	opened, err := store.Open(context.Background(), dataDirectory, store.Options{Processes: procinfo.System{}, Prompt: store.Prompt{System: "system", Tools: "[]"}})
	if err != nil {
		t.Fatal(err)
	}
	if err = opened.RecordSandboxFolders(context.Background(), []string{home}); err != nil {
		t.Fatal(err)
	}
	if _, err = opened.DB.Exec(fmt.Sprintf("PRAGMA user_version=%d", store.FloorSchema)); err != nil {
		t.Fatal(err)
	}
	if err = opened.Close(); err != nil {
		t.Fatal(err)
	}
	evidence, probeErr := procinfo.ProbeRouting()
	// The test may run from a uio command, where doctor does not open the database.
	evidence.Route.Agent = false
	report := Collect(evidence, probeErr, dataDirectory, load)
	if !slices.ContainsFunc(report.PathIssues, func(issue sandbox.PathIssue) bool {
		return issue.Kind == "read_folder" && issue.Path == link && issue.Folder == home
	}) {
		t.Fatalf("the lost folder is not reported: %+v", report.PathIssues)
	}
	if text := Text(report); !strings.Contains(text, "--forget-folder") {
		t.Fatal(text)
	}
}

// TestDoctorReportsShadowedWrapperOnPath protects the sandbox PATH report: an unreadable PATH folder and the command that replaces a wrapper in it are listed as facts, and only a command that is lost without a replacement is a problem.
func TestDoctorReportsShadowedWrapperOnPath(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	wrapperDirectory := filepath.Join(home, "custom-wrappers")
	if err := os.MkdirAll(wrapperDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	wrapper := filepath.Join(wrapperDirectory, "rm")
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", wrapperDirectory+":/usr/bin:/bin")
	dataDirectory := t.TempDir()
	evidence, probeErr := procinfo.ProbeRouting()
	report := Collect(evidence, probeErr, dataDirectory, load)
	check := commandCheck(report, "sandbox_path")
	if check.Status != "ok" || check.Reason != "entries_dropped" || check.Remedy != "" {
		t.Fatalf("expected no sandbox_path warning, got %+v (issues=%+v)", check, report.PathIssues)
	}
	var foundFolder, foundCommand bool
	for _, issue := range report.PathIssues {
		if issue.Kind == "path_folder" && issue.Path == wrapperDirectory && issue.Reason == "outside_sandbox" {
			foundFolder = true
		}
		if issue.Kind == "command" && issue.Name == "rm" && issue.Path == wrapper && issue.Reason == "outside_sandbox" && issue.Shadows != "" {
			foundCommand = true
		}
	}
	if !foundFolder || !foundCommand {
		t.Fatalf("expected dropped folder and shadowed rm in %s, got %+v", wrapperDirectory, report.PathIssues)
	}
	text := Text(report)
	if !strings.Contains(text, "  not on PATH: "+wrapperDirectory+"\n") || !strings.Contains(text, "  rm runs as /bin/rm instead of "+wrapper+"\n") || strings.Contains(text, "inside the sandbox") {
		t.Fatalf("expected PATH facts without a problem in doctor text:\n%s", text)
	}
	// fd is on the list of commands the model is told about, and macOS has none of its own.
	lost := filepath.Join(wrapperDirectory, "fd")
	if err := os.WriteFile(lost, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	report = Collect(evidence, probeErr, dataDirectory, load)
	if check = commandCheck(report, "sandbox_path"); check.Status != "warning" || check.Reason != "unreadable_path_entries" {
		t.Fatalf("expected sandbox_path warning, got %+v (issues=%+v)", check, report.PathIssues)
	}
	if text = Text(report); !strings.Contains(text, "Problem: Commands that do not work inside the sandbox: fd ("+lost+"). Add their folders to sandbox.read_paths") {
		t.Fatalf("expected the lost command in doctor text:\n%s", text)
	}
}
