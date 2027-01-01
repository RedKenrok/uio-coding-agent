package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// preferenceConfig writes settings with a root model, a child model and the given delegation policy, so tests can check which model and effort a subagent gets.
func preferenceConfig(t *testing.T, fixture *testFixture, fakeProvider *delegationRecorder, policy string) {
	t.Helper()
	fakeProvider.configure(fixture, "[models.\"recorder/child-large\"]\ncontext_window = 1000000\nmax_output_tokens = 4000\nefforts = [\"low\",\"high\"]\n")
	path := filepath.Join(filepath.Dir(fixture.dataDirectory), "config", "uio", "config.toml")
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Replace(string(content), "[subagents]\nmodel = \"recorder/child\"\neffort = \"high\"", "[subagents]\n"+policy, 1)
	if err = os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
}

// TestSubagentDefaultsAndStickyFollowups protects subagent choices. A child starts with the root's subagent defaults, a follow-up keeps the choice admitted with its conversation even when the defaults change, and a fresh child takes the new defaults.
func TestSubagentDefaultsAndStickyFollowups(t *testing.T) {
	fixture := setup(t)
	fakeProvider := delegateRecorder(t, fmt.Sprintf("%q --name worker --model recorder/child-large --effort high 'first'; %q --name worker 'follow up'", binary, binary))
	preferenceConfig(t, fixture, fakeProvider, "model = \"recorder/child\"\neffort = \"low\"")
	fixture.runReal(0, "--trust", "root one")
	fakeProvider.mutex.Lock()
	fakeProvider.command = fmt.Sprintf("%q --name worker 'next root'", binary)
	fakeProvider.mutex.Unlock()
	// A follow-up keeps the choice admitted with its conversation even when the root's defaults change.
	preferenceConfig(t, fixture, fakeProvider, "model = \"recorder/child\"\neffort = \"\"")
	fixture.runReal(0, "changed defaults")
	fakeProvider.mutex.Lock()
	fakeProvider.command = fmt.Sprintf("%q --name fresh 'fresh child'", binary)
	fakeProvider.mutex.Unlock()
	preferenceConfig(t, fixture, fakeProvider, "model = \"recorder/child\"\neffort = \"low\"")
	fixture.runReal(0, "fresh child")
	rows, err := fixture.database().Query(`SELECT provider||'/'||model,effort FROM runs WHERE role='subagent' ORDER BY rowid`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	want := []string{"recorder/child-large high", "recorder/child-large high", "recorder/child-large high", "recorder/child low"}
	var got []string
	for rows.Next() {
		var model, effort string
		if err = rows.Scan(&model, &effort); err != nil {
			t.Fatal(err)
		}
		got = append(got, model+" "+effort)
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatal(got, toolOutput(fixture))
	}
	var roots int
	if err = fixture.database().QueryRow(`SELECT count(DISTINCT root_run_id) FROM runs WHERE role='subagent'`).Scan(&roots); err != nil || roots != 3 {
		t.Fatal(roots, err)
	}
	output, _ := fixture.runReal(0, "settings", "--conversation", fixture.status().ID, "--json")
	var inspection struct {
		Derived map[string]json.RawMessage `json:"derived"`
	}
	if err = json.Unmarshal([]byte(output), &inspection); err != nil || len(inspection.Derived["historical_subagent_model"]) == 0 {
		t.Fatal(output, err)
	}
	assertTreeFinished(fixture)
}

// TestSubagentRootDefaultsProjectAndInvalidAdmission protects subagent choices. A child reads its own project layer, but the root's subagent defaults choose its model. An unsupported effort is refused with exit code 2, and a child cannot set subagent defaults.
func TestSubagentRootDefaultsProjectAndInvalidAdmission(t *testing.T) {
	fixture := setup(t)
	command := fmt.Sprintf("%q --name worker --effort high 'child'; %q --name worker --effort unsupported 'bad'; printf 'invalid=%%s\\n' $?; %q --subagent-effort low 'bad flag'; printf 'delegation=%%s\\n' $?", binary, binary, binary)
	// The child sees its own project layer, but the root's subagent defaults choose its model.
	childDirectory := filepath.Join(fixture.workingDirectory, "child")
	if err := os.Mkdir(childDirectory, 0700); err != nil {
		t.Fatal(err)
	}
	projectConfig(t, childDirectory, "model = 'recorder/parent'\neffort = 'low'\n[subagents]\nmodel = 'recorder/parent'\neffort = 'low'\n")
	fakeProvider := delegateRecorder(t, "cd child; "+command)
	preferenceConfig(t, fixture, fakeProvider, "model = \"recorder/child\"\neffort = \"low\"")
	fixture.runReal(0, "--trust", "root")
	var count int
	var model, effort string
	if err := fixture.database().QueryRow(`SELECT count(*),provider||'/'||model,effort FROM runs WHERE role='subagent'`).Scan(&count, &model, &effort); err != nil {
		t.Fatal(err)
	}
	if count != 1 || model != "recorder/child" || effort != "high" {
		t.Fatal(count, model, effort, toolOutput(fixture))
	}
	output := toolOutput(fixture)
	for _, needle := range []string{"invalid=2", "delegation=2"} {
		if !strings.Contains(output, needle) {
			t.Fatal(needle, output)
		}
	}
	assertTreeFinished(fixture)
}

// TestSubagentMixedModelCeilingsAndScopedPolicyInspection protects limits and inspection. Each child's requests use its own model's output ceiling, and the delegation policy can be inspected by scope.
func TestSubagentMixedModelCeilingsAndScopedPolicyInspection(t *testing.T) {
	fixture := setup(t)
	command := fmt.Sprintf("%q --name small --model recorder/child --effort low 'small' & a=$!; %q --name large --model recorder/child-large --effort high 'large' & b=$!; wait $a; wait $b; %q settings get subagents.model --json; %q settings --conversation large --json", binary, binary, binary, binary)
	fakeProvider := delegateRecorder(t, command)
	preferenceConfig(t, fixture, fakeProvider, "model = \"recorder/child\"\neffort = \"low\"")
	fixture.runReal(0, "--trust", "root")
	// Each child's requests use its own model's output ceiling, which its token cap is checked against.
	ceilings := map[string]bool{}
	fakeProvider.mutex.Lock()
	for _, content := range fakeProvider.requests {
		var request struct {
			Model     string `json:"model"`
			MaxOutput int64  `json:"max_output_tokens"`
		}
		if err := json.Unmarshal(content, &request); err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(request.Model, "child") {
			ceilings[fmt.Sprint(request.Model, " ", request.MaxOutput)] = true
		}
	}
	fakeProvider.mutex.Unlock()
	if len(ceilings) != 2 || !ceilings["child 1000"] || !ceilings["child-large 4000"] {
		t.Fatal("child did not use its own model's ceiling", ceilings)
	}
	output := toolOutput(fixture)
	for _, needle := range []string{"historical_subagent_model", "root_run", "recorder/child-large"} {
		if !strings.Contains(output, needle) {
			t.Fatal(needle, output)
		}
	}
	assertTreeFinished(fixture)
}

// TestSubagentUnconfiguredRootPermitsOverrides protects the default delegation policy. When the root sets no subagent policy, the model and effort flags of a child are honored.
func TestSubagentUnconfiguredRootPermitsOverrides(t *testing.T) {
	fixture := setup(t)
	fakeProvider := delegateRecorder(t, fmt.Sprintf("%q --model recorder/child --effort high 'child'", binary))
	preferenceConfig(t, fixture, fakeProvider, "")
	fixture.runReal(0, "--trust", "root")
	var model, effort string
	if err := fixture.database().QueryRow(`SELECT provider||'/'||model,effort FROM runs WHERE role='subagent'`).Scan(&model, &effort); err != nil || model != "recorder/child" || effort != "high" {
		t.Fatal(model, effort, err, toolOutput(fixture))
	}
	assertTreeFinished(fixture)
}

// TestPrimaryInspectsLiveRootPolicyAndSubagentCannot protects inspection of subagent defaults. The primary agent inspects the live root choice its subagents start with, and a subagent gets the same refusal for inspecting as for delegating.
func TestPrimaryInspectsLiveRootPolicyAndSubagentCannot(t *testing.T) {
	fixture := setup(t)
	fakeProvider := delegateRecorder(t, fmt.Sprintf("%q settings get subagents.effort --json; %q --name worker 'child'", binary, binary))
	fakeProvider.childCommand = fmt.Sprintf("%q settings get subagents.effort --json; printf 'inspect=%%s\\n' $?; %q 'grandchild'; printf 'nested=%%s\\n' $?", binary, binary)
	preferenceConfig(t, fixture, fakeProvider, "model = \"recorder/child\"\neffort = \"high\"")
	fixture.runReal(0, "--trust", "root")
	output := func(role string) string {
		var payload string
		if err := fixture.database().QueryRow(`SELECT json_extract(e.payload_json,'$.result.model_output') FROM events e JOIN runs r ON r.id=e.run_id WHERE e.kind='tool_result' AND r.role=?`, role).Scan(&payload); err != nil {
			t.Fatal(err)
		}
		return payload
	}
	for role, needles := range map[string][]string{
		"primary":  {`"subagent_effort":"high"`, `"kind":"root_run"`},
		"subagent": {"inspect=5", "nested=5", "uio settings is not available to subagents"},
	} {
		payload := output(role)
		for _, needle := range needles {
			if !strings.Contains(payload, needle) {
				t.Fatal(role, needle, payload)
			}
		}
	}
	var root, child string
	if err := fixture.database().QueryRow(`SELECT id FROM runs WHERE role='primary'`).Scan(&root); err != nil {
		t.Fatal(err)
	}
	if err := fixture.database().QueryRow(`SELECT conversation_id FROM runs WHERE role='subagent'`).Scan(&child); err != nil {
		t.Fatal(err)
	}
	settings, _ := fixture.runReal(0, "settings", "--conversation", child, "--json")
	if !strings.Contains(settings, root) || !strings.Contains(settings, `"historical_subagent_model"`) {
		t.Fatal(settings)
	}
	assertTreeFinished(fixture)
}
