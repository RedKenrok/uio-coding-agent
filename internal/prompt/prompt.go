// Package prompt owns every piece of model-visible text the harness writes: the frozen system text and tool schema, the discovery context of a first message, change notices, delegation guidance and request labels. The store persists the finished text without composing it.
package prompt

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/applypatch"
	"github.com/RedKenrok/uio-coding-agent/internal/buildinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// System is the system prompt text of a conversation with the default settings, which leave out apply_patch and include bash_session.
var System = SystemText(string(applypatch.FormatNone), true)

// SystemText builds the fixed harness guidance placed in the system role: shared behavior rules, Bash execution rules, which explain bash_session when session is true, and how to edit files, which is the model's apply_patch format or, without apply_patch, the use of git apply and sed. Project-specific context stays in the first user message.
func SystemText(editFormat string, session bool) string {
	lines := []string{
		SharedGuidance,
		"Use Bash. " + BashProcessGuidance(session),
	}
	if guidance := EditGuidance(editFormat); guidance != "" {
		lines = append(lines, guidance)
	}
	return strings.Join(lines, "\n")
}

// toolDescription explains the command list. The limit is part of the schema, so a model that follows the schema never sends a list the run refuses unless the limit was lowered.
var toolDescription = strings.TrimSpace(toolDescriptionText)

// toolDescriptionText is the wording of toolDescription, kept in a text file so the prompt reads as prose. %d stands for the limit.
//
//go:embed tool-description.txt
var toolDescriptionText string

// ToolSchema is the neutral Bash tool declaration for a command list of at most limit items.
func ToolSchema(limit int) string {
	// Encoding a string cannot fail.
	description, _ := textutil.EncodeJSON(fmt.Sprintf(toolDescription, limit))
	return fmt.Sprintf(`[{"name":"bash","description":%s,"parameters":{"type":"object","properties":{`+
		`"commands":{"type":"array","items":{"type":"string"},"minItems":1,"maxItems":%d},`+
		`"timeout_seconds":{"type":["integer","null"],"minimum":1},`+
		`"verbatim":{"type":["boolean","null"]}},`+
		`"required":["commands","timeout_seconds","verbatim"],"additionalProperties":false}}]`, description, limit)
}

// Contract is the prompt that new conversations freeze with the default settings, with the command list limit of the run that admits their first message.
func Contract(limit int) store.Prompt { return ContractFor(limit, string(applypatch.FormatNone), true) }

// ContractFor builds the frozen prompt contract for a conversation with the given command list limit and apply_patch edit format. Session says whether the run has bash_session. Subagents use the same shape with their own model's edit format.
func ContractFor(limit int, editFormat string, session bool) store.Prompt {
	if editFormat == "" {
		editFormat = "apply_patch"
	}
	return store.Prompt{System: SystemText(editFormat, session), Tools: ToolSchema(limit)}
}

// ErrFrozenTools marks a conversation whose frozen tool declaration this build cannot honor. The caller adds the remedy, because only it knows who reads the error.
var ErrFrozenTools = errors.New("unsupported frozen tool contract")

// CheckTools prevents a future schema from quietly selecting an implementation with different semantics. A frozen schema is supported when it is exactly the current declaration for the list limit it froze.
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
	if version == buildinfo.ToolSchema && json.Unmarshal([]byte(tools), &frozen) == nil && len(frozen) == 1 {
		if limit := frozen[0].Parameters.Properties.Commands.MaxItems; limit > 0 && tools == ToolSchema(limit) {
			return nil
		}
	}
	return ErrFrozenTools
}
