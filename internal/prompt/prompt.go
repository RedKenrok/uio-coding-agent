// Package prompt owns every piece of model-visible text the harness writes: the frozen system text and tool schema, the project context of a first message, change notices, delegation guidance and request labels. The store persists the finished text without composing it.
package prompt

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/applypatch"
	"github.com/RedKenrok/uio-coding-agent/internal/buildinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// NoToolsGuidance is all that a conversation that starts without tools reads about them. The tool stays declared, so tools can be granted later without changing the start of the requests.
const NoToolsGuidance = "You have no tool access."

// Rules is what the tool rules of a run depend on.
type Rules struct {
	// Directory is where commands start.
	Directory string
	// Commands are the available commands that the rules name.
	Commands []string
	// Settings gives the Bash version, the edit format, the kinds of files the model reads, the sandbox and the project checks.
	Settings  store.ContextSettings
	Role      core.RunRole
	Subagents core.SubagentSettings
}

// Text renders the tool rules, one subject per line, and leaves out what does not apply. The system prompt, the message that grants tools for the first time and the notice of a fork in another folder all use it, so they cannot tell the model different things.
func (rules Rules) Text() string {
	lines := []string{bashGuidance(rules.Settings.BashVersion, rules.Directory)}
	if len(rules.Commands) > 0 {
		lines = append(lines, "Non-exhaustive list of available Bash commands: "+strings.Join(rules.Commands, ", ")+".")
	}
	primary := rules.Role == core.RolePrimary
	optional := []string{FileGuidance(rules.Settings.Images, rules.Settings.PDFs), EditGuidance(rules.Settings.EditFormat), rules.Settings.Sandbox}
	if primary {
		optional = append(optional, Delegation(rules.Subagents))
	}
	if primary && len(rules.Settings.Checks) > 0 {
		optional = append(optional, ChecksGuidance(rules.Settings.Checks))
	}
	for _, line := range optional {
		if line != "" {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

// SystemText builds the system prompt: everything uio says at the start of a conversation. What the project and the user say stays in the first message, because it must not rank as high as the rules of uio. Without tools, the rules are left out.
func SystemText(tools bool, rules Rules) string {
	if !tools {
		return SharedGuidance + "\n" + NoToolsGuidance
	}
	return SharedGuidance + "\n" + rules.Text()
}

// toolDescription explains the command list. The limit is part of the schema, so a model that follows the schema never sends a list the run refuses unless the limit was lowered.
var toolDescription = strings.TrimSpace(toolDescriptionText)

// toolDescriptionText is the wording of toolDescription, kept in a text file so the prompt reads as prose. %d stands for the limit.
//
//go:embed tool-description.txt
var toolDescriptionText string

// sessionDeclaration declares bash_session. Its scripts share their state, so the tool takes one script and no list.
const sessionDeclaration = `{"name":"bash_session","description":"Run a Bash script in a session that keeps variables, functions and cd for later bash_session calls of this run. The first script starts in the pinned directory. Scripts run one at a time, in order. Use bash for independent commands. timeout_seconds and verbatim work as in bash.","parameters":{"type":"object","properties":{"script":{"type":"string"},"timeout_seconds":{"type":["integer","null"],"minimum":1},"verbatim":{"type":["boolean","null"]}},"required":["script","timeout_seconds","verbatim"],"additionalProperties":false}}`

// ToolSchema is the neutral declaration of the tools: bash with a command list of at most limit items, and with session also bash_session.
func ToolSchema(limit int, session bool) string {
	// Encoding a string cannot fail.
	description, _ := textutil.EncodeJSON(fmt.Sprintf(toolDescription, limit))
	declaration := fmt.Sprintf(`{"name":"bash","description":%s,"parameters":{"type":"object","properties":{`+
		`"commands":{"type":"array","items":{"type":"string"},"minItems":1,"maxItems":%d},`+
		`"timeout_seconds":{"type":["integer","null"],"minimum":1},`+
		`"verbatim":{"type":["boolean","null"]}},`+
		`"required":["commands","timeout_seconds","verbatim"],"additionalProperties":false}}`, description, limit)
	if session {
		declaration += "," + sessionDeclaration
	}
	return "[" + declaration + "]"
}

// ToolNames returns the names of the tools that a declaration holds, or nil when it cannot be read.
func ToolNames(declaration string) []string {
	var tools []struct {
		Name string `json:"name"`
	}
	if json.Unmarshal([]byte(declaration), &tools) != nil {
		return nil
	}
	names := make([]string, len(tools))
	for index, tool := range tools {
		names[index] = tool.Name
	}
	return names
}

// Contract is a prompt with the default settings and without facts of a project. A command that opens storage before it knows the conversation uses it, and an admission replaces it.
func Contract(limit int) store.Prompt {
	return ContractFor(ToolSchema(limit, true), true, Rules{Settings: store.ContextSettings{EditFormat: string(applypatch.FormatNone)}})
}

// ContractFor builds the prompt contract that a conversation freezes with its first message: the system prompt for the run's tool access and rules, and the declaration of the tools. The tools are declared without tool access too, so a later grant keeps the contract.
func ContractFor(declaration string, tools bool, rules Rules) store.Prompt {
	return store.Prompt{System: SystemText(tools, rules), Tools: declaration}
}

// ErrFrozenTools marks a conversation whose frozen tool declaration this build cannot honor. The caller adds the remedy, because only it knows who reads the error.
var ErrFrozenTools = errors.New("unsupported frozen tool contract")

// withoutDescriptions returns a declaration without the descriptions of its tools, or nothing when it cannot be read.
func withoutDescriptions(declaration string) string {
	var tools []map[string]json.RawMessage
	if json.Unmarshal([]byte(declaration), &tools) != nil {
		return ""
	}
	for _, tool := range tools {
		delete(tool, "description")
	}
	// Encoding values that were just decoded cannot fail.
	encoded, _ := textutil.EncodeJSON(tools)
	return string(encoded)
}

// CheckTools prevents a future schema from quietly selecting an implementation with different semantics. A frozen schema is supported when it declares the same tools with the same parameters as the current declaration for the list limit it froze, with or without bash_session. Its descriptions may differ, because a conversation keeps the wording it started with, and a change of meaning raises buildinfo.ToolSchema.
func CheckTools(version int, tools string) error {
	var frozen []struct {
		Parameters struct {
			Properties struct {
				Commands struct {
					MaxItems int `json:"maxItems"`
				} `json:"commands"`
			} `json:"properties"`
		} `json:"parameters"`
	}
	if version == buildinfo.ToolSchema && json.Unmarshal([]byte(tools), &frozen) == nil && len(frozen) > 0 {
		if limit := frozen[0].Parameters.Properties.Commands.MaxItems; limit > 0 && slices.Contains([]string{withoutDescriptions(ToolSchema(limit, false)), withoutDescriptions(ToolSchema(limit, true))}, withoutDescriptions(tools)) {
			return nil
		}
	}
	return ErrFrozenTools
}
