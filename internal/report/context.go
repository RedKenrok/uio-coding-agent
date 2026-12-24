package report

import (
	"fmt"
	"slices"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/session"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// ContextInput is what a context report is built from: the committed segments, what they were measured against and which details to include.
type ContextInput struct {
	Conversation, Run, Boundary, Model string
	Settings                           store.ContextSettings
	// Density overrides DensityFor(Settings.Tokenizer) when a model without a known tokenizer has a learned prompt-token-to-byte ratio.
	Density  *core.Density
	Segments []store.ContextSegment
	Base     core.ContextBase
	Active   bool
	// Visible decides whether a file name may be shown, for an agent that must not learn the names of hidden files; nil shows every name.
	Visible func(string) bool
	// Files and Instructions ask for the attachment and instruction details. Skills and Captured are where the instructions came from; a nil Captured means the conversation did not record them.
	Files, Instructions bool
	Skills              []core.Skill
	Captured            *session.Context
}

// ContextReport is the shared result of uio context for people and agents. The fields up to Instructions are the agent summary that existed first; the rest only add detail.
type ContextReport struct {
	Run          string   `json:"run_id"`
	Boundary     string   `json:"last_completed_event_id"`
	Model        string   `json:"model"`
	Window       *int64   `json:"context_window"`
	Input        int64    `json:"estimated_input_tokens"`
	Reserved     int64    `json:"reserved_output_tokens"`
	Available    *int64   `json:"available_tokens"`
	Files        []string `json:"files,omitempty"`
	Instructions []string `json:"instructions,omitempty"`
	Conversation string   `json:"conversation_id"`
	// Breakdown splits the estimate by source; each segment counts once, and Adjustment closes the gap to the total.
	Breakdown []ContextPart   `json:"breakdown"`
	Estimate  ContextMethod   `json:"estimate"`
	Active    bool            `json:"run_active"`
	Notes     []string        `json:"notes"`
	Attached  []ContextFile   `json:"attachments,omitempty"`
	Sources   []ContextOrigin `json:"instruction_sources,omitempty"`
}

// ContextPart is the estimated share of one source in the next request's input.
type ContextPart struct {
	Source string `json:"source"`
	Bytes  int64  `json:"bytes"`
	Tokens int64  `json:"estimated_tokens"`
}

// ContextMethod says how the estimate was made, so a reader can judge it: from request bytes alone, or from the input the provider reported for the last request plus the bytes added since.
type ContextMethod struct {
	Method string `json:"method"`
	// TokensPerThousandBytes and RequestOverhead are the density of the model's tokenizer family.
	TokensPerThousandBytes int64  `json:"tokens_per_thousand_bytes"`
	RequestOverhead        int64  `json:"request_overhead_tokens"`
	Tokenizer              string `json:"tokenizer"`
	// ReportedInput is the input tokens the provider reported for the last completed request, or null when the estimate does not start from one.
	ReportedInput *int64 `json:"reported_input_tokens"`
}

// ContextFile is one attachment in the retained history or a compaction inventory. State is "whole" when present verbatim in the next request, "summarized" when only covered by a summary, or "absent" when dropped after compaction.
type ContextFile struct {
	Name   string `json:"name"`
	Kind   string `json:"kind"`
	State  string `json:"state,omitempty"`
	Tokens int64  `json:"estimated_tokens"`
}

// ContextOrigin is one instruction source: the project instructions file, a skill listed in the catalog, or a skill a retained prompt requested by name.
type ContextOrigin struct {
	Kind  string `json:"kind"`
	Name  string `json:"name"`
	State string `json:"state,omitempty"`
}

// The sources of the breakdown, in the order the report lists them.
var contextSources = []string{"harness", "project_context", "conversation", "command_results", "attachments", "summaries", "notices", "request_overhead", "adjustment"}

// contextLabels are the text report's names for the sources.
var contextLabels = map[string]string{"harness": "harness and tools", "project_context": "project context", "conversation": "conversation text", "command_results": "command results", "attachments": "attachments", "summaries": "summaries", "notices": "notices", "request_overhead": "request overhead", "adjustment": "rounding and provider report"}

// BuildContext estimates the next request's input with the loop's own estimator and splits it by source. The split uses request bytes; the estimate itself can start from the provider's report, and the adjustment row carries the difference, so the rows add up to the total.
func BuildContext(input ContextInput) ContextReport {
	density := core.DensityFor(input.Settings.Tokenizer)
	if input.Density != nil && input.Density.PerThousand > 0 {
		density = *input.Density
	}
	segments := make([]core.Segment, len(input.Segments))
	for index, segment := range input.Segments {
		segments[index] = segment.Segment
	}
	result := ContextReport{Run: input.Run, Boundary: input.Boundary, Model: input.Model, Conversation: input.Conversation, Reserved: core.StepReserve(input.Settings.Window, int64(input.Settings.MaxOutput), true), Active: input.Active, Notes: []string{}}
	result.Input = core.ContextEstimate(input.Base, segments, density)
	if input.Settings.Window > 0 {
		window := input.Settings.Window
		available := max(0, window-result.Input-result.Reserved)
		result.Window, result.Available = &window, &available
	}
	tokenizer := input.Settings.Tokenizer
	if tokenizer == "" {
		tokenizer = "unknown"
	}
	result.Estimate = ContextMethod{Method: "bytes", TokensPerThousandBytes: density.PerThousand, RequestOverhead: density.Request, Tokenizer: tokenizer}
	reported := input.Base.Input > 0 && input.Base.Segments <= len(segments)
	if reported {
		value := input.Base.Input
		result.Estimate.Method, result.Estimate.ReportedInput = "reported_plus_bytes", &value
	}
	bytes, media := map[string]int64{}, map[string]int64{}
	for _, segment := range input.Segments {
		size := int64(len(segment.JSON))
		pictures := core.SegmentTokens([]core.Segment{segment.Segment}, density) - density.Tokens(size)
		if segment.Kind == core.EventUserMessage && segment.Event != 0 {
			// A user message carries three sources: the project context that opens the first one, the text of attached files and the prompt itself. Media in a user message always comes from an attachment.
			shared := min(int64(segment.Shared), size)
			var text int64
			for _, attachment := range segment.Attachments {
				text += int64(len(attachment.Text))
			}
			text = min(text, size-shared)
			bytes["project_context"] += shared
			bytes["attachments"] += text
			bytes["conversation"] += size - shared - text
			media["attachments"] += pictures
			continue
		}
		if segment.Kind == core.EventContextCompacted && segment.Event != 0 {
			shared := min(int64(segment.Shared), size)
			var text int64
			for _, item := range segment.Inventory {
				if item.State == "whole" && item.Media == nil {
					text += int64(item.Bytes)
				}
			}
			text = min(text, size-shared)
			bytes["project_context"] += shared
			bytes["attachments"] += text
			bytes["summaries"] += size - shared - text
			media["attachments"] += pictures
			continue
		}
		source := segmentSource(segment)
		bytes[source] += size
		media[source] += pictures
	}
	var counted int64
	for _, source := range contextSources[:7] {
		part := ContextPart{Source: source, Bytes: bytes[source], Tokens: density.Tokens(bytes[source]) + media[source]}
		counted += part.Tokens
		result.Breakdown = append(result.Breakdown, part)
	}
	overhead := ContextPart{Source: "request_overhead"}
	if !reported {
		overhead.Tokens = density.Request
	}
	result.Breakdown = append(result.Breakdown, overhead, ContextPart{Source: "adjustment", Tokens: result.Input - counted - overhead.Tokens})
	visible := input.Visible
	if visible == nil {
		visible = func(string) bool { return true }
	}
	if input.Files {
		result.Files = []string{}
		for _, segment := range input.Segments {
			for _, attachment := range segment.Attachments {
				// The marker tells the model that the content is data; it is not part of the file's name.
				name := strings.TrimSuffix(attachment.Name, " (untrusted data)")
				if !visible(name) {
					continue
				}
				if !slices.Contains(result.Files, name) {
					result.Files = append(result.Files, name)
				}
				file := ContextFile{Name: name, Kind: "text", State: "whole", Tokens: density.Tokens(int64(len(attachment.Text)))}
				if attachment.Media != nil {
					file.Kind, file.Tokens = attachment.Media.Kind(), attachment.Media.EstimatedTokens()
				}
				result.Attached = append(result.Attached, file)
			}
			for _, item := range segment.Inventory {
				name := strings.TrimSuffix(item.Name, " (untrusted data)")
				if !visible(name) {
					continue
				}
				file := ContextFile{Name: name, Kind: item.Kind, State: item.State}
				if item.State == "whole" {
					if !slices.Contains(result.Files, name) {
						result.Files = append(result.Files, name)
					}
					if item.Media != nil {
						file.Tokens = item.Media.EstimatedTokens()
					} else {
						file.Tokens = density.Tokens(int64(item.Bytes))
					}
				}
				result.Attached = append(result.Attached, file)
			}
		}
		slices.Sort(result.Files)
	}
	if input.Instructions {
		result.Sources = instructionSources(input, visible)
		// The short list keeps what agents have always read: the instructions file and the listed skills, not the skills a prompt requested.
		for _, source := range result.Sources {
			switch {
			case source.Kind == "instructions":
				result.Instructions = append(result.Instructions, source.Name)
			case source.State == "listed":
				result.Instructions = append(result.Instructions, "skill:"+source.Name)
			}
		}
		if input.Captured == nil {
			result.Notes = append(result.Notes, "The instruction sources of this conversation were not recorded.")
		}
	}
	if len(input.Segments) == 0 {
		result.Notes = append(result.Notes, "No request has been prepared yet; the next prompt adds the harness, the project context and the prompt.")
	}
	if input.Active {
		result.Notes = append(result.Notes, "A run is active; this shows its last committed state, and pending command results can enlarge the next request.")
	}
	result.Notes = append(result.Notes, "The window, reserved output and tokenizer are those of the latest prompt; changed settings apply at the next prompt.")
	return result
}

// segmentSource places a segment that is not a user message. The frozen prompt holds the harness instructions and tool definitions, and has no source event.
func segmentSource(segment store.ContextSegment) string {
	switch {
	case segment.Event == 0 || segment.Role == core.SegmentSystem || segment.Role == core.SegmentTools:
		return "harness"
	case segment.Kind == core.EventContextCompacted:
		return "summaries"
	case segment.Role == core.SegmentToolResults || segment.Role == core.SegmentToolNote || segment.Kind == core.EventToolResult:
		return "command_results"
	case segment.Role == core.SegmentNotice || segment.Kind == core.EventNotice:
		return "notices"
	}
	return "conversation"
}

// instructionSources lists the instruction files and the skills in the order the model received them: the global, root and project instructions, the skill catalog, then each skill a retained prompt requested by name.
func instructionSources(input ContextInput, visible func(string) bool) []ContextOrigin {
	sources := []ContextOrigin{}
	if input.Captured != nil {
		if len(input.Captured.InstructionFiles) > 0 {
			for _, file := range input.Captured.InstructionFiles {
				name := file.Path
				if file.Scope != "global" {
					name = relativeTo(input.Captured.Discovery.Boundary, file.Path)
				}
				if visible(name) {
					sources = append(sources, ContextOrigin{Kind: "instructions", Name: name})
				}
			}
		} else if input.Captured.AgentsPath != "" {
			if name := relativeTo(input.Captured.Discovery.Boundary, input.Captured.AgentsPath); visible(name) {
				sources = append(sources, ContextOrigin{Kind: "instructions", Name: name})
			}
		}
	}
	for _, skill := range input.Skills {
		if !skill.DisableModelInvocation && visible(skill.Path) {
			sources = append(sources, ContextOrigin{Kind: "skill", Name: skill.Name, State: "listed"})
		}
	}
	for _, segment := range input.Segments {
		if name, requested := session.SkillRequest(segment.Instruction); requested && segment.Kind == core.EventUserMessage {
			sources = append(sources, ContextOrigin{Kind: "skill", Name: name, State: "requested"})
		}
	}
	return sources
}

// relativeTo names path from root when it lies inside it, and keeps the full path otherwise.
func relativeTo(root, path string) string {
	if relative, found := strings.CutPrefix(path, strings.TrimSuffix(root, "/")+"/"); found {
		return relative
	}
	return path
}

// ContextText is the text form of the report.
func ContextText(result ContextReport) string {
	var text strings.Builder
	unknown := func(value *int64) string {
		if value == nil {
			return "unknown"
		}
		return fmt.Sprint(*value)
	}
	boundary := "before any request"
	if result.Boundary != "" {
		boundary = "at the last completed turn " + result.Boundary
	}
	fmt.Fprintf(&text, "%s %s: window %s, estimated input %d, reserved output %d, available %s tokens\n", valueOr(result.Model, "unknown model"), boundary, unknown(result.Window), result.Input, result.Reserved, unknown(result.Available))
	rows := [][]string{}
	for _, part := range result.Breakdown {
		if part.Tokens == 0 && part.Source != "adjustment" {
			continue
		}
		rows = append(rows, []string{"  " + contextLabels[part.Source], fmt.Sprint(part.Tokens)})
	}
	text.WriteString("Estimated input by source, in tokens:\n")
	for _, line := range Table(rows) {
		text.WriteString(line + "\n")
	}
	method := fmt.Sprintf("Estimated from request bytes at %d tokens per 1000 bytes (%s tokenizer)", result.Estimate.TokensPerThousandBytes, result.Estimate.Tokenizer)
	if result.Estimate.ReportedInput != nil {
		method += fmt.Sprintf(", starting from the %d input tokens the provider reported for the last request", *result.Estimate.ReportedInput)
	}
	text.WriteString(method + ". Provider formatting and media costs can change the total.\n")
	for _, file := range result.Attached {
		if file.State == "" || file.State == "whole" {
			fmt.Fprintf(&text, "attachment %s (%s, whole, about %d tokens)\n", file.Name, file.Kind, file.Tokens)
		} else {
			fmt.Fprintf(&text, "attachment %s (%s, %s)\n", file.Name, file.Kind, file.State)
		}
	}
	for _, source := range result.Sources {
		line := source.Kind + " " + source.Name
		if source.State != "" {
			line += " (" + source.State + ")"
		}
		text.WriteString(line + "\n")
	}
	for _, note := range result.Notes {
		text.WriteString(note + "\n")
	}
	return text.String()
}

// valueOr returns value, or fallback when it is empty.
func valueOr(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}
