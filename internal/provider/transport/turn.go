package transport

import (
	"encoding/json"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/projection"
)

// OutputLimit is the error of a response that stopped at the request's output ceiling. Every protocol reports it in the same words, so the user sees one message whichever provider ran. The provider bills such a response, so its usage goes along when both token counts are known; anything less stays unknown.
func OutputLimit(usage core.Usage) error {
	limit := &core.LimitError{Kind: core.LimitOutput, Message: "provider output token limit reached"}
	if usage.Known() {
		limit.Usage = &usage
	}
	return limit
}

// LoopLimit is the error of a response that the server stopped because it repeated itself. It carries the usage like OutputLimit, because the repeated tokens were spent.
func LoopLimit(usage core.Usage) error {
	limit := &core.LimitError{Kind: core.LimitLoop, Message: "the model repeated itself and was stopped"}
	if usage.Known() {
		limit.Usage = &usage
	}
	return limit
}

// FullOutput is the error of a response whose finish reason says that its output is full. detail is the oiu_stop_detail field that oiu adds next to that reason when its loop detector stopped the response. It stays raw, so a missing value or one this build does not know, of any type, counts as the output ceiling.
func FullOutput(detail json.RawMessage, usage core.Usage) error {
	if string(detail) == `"loop"` {
		return LoopLimit(usage)
	}
	return OutputLimit(usage)
}

// Response is what an adapter assembled from a finished stream, before it becomes a turn.
type Response struct {
	ID string
	// Replay is the assistant output in the protocol's replay form, which later requests send back.
	Replay json.RawMessage
	// ReasonKey, Reason and IgnoredDeltas make up the validation record of the response: how it finished, such as "finish_reason" "stop", and any unknown delta types the parser ignored. An adapter whose provider sends the whole response at the end sets Raw to it instead.
	ReasonKey     string
	Reason        string
	IgnoredDeltas []string
	Raw           json.RawMessage
	Usage         core.Usage
}

// Turn ends every adapter's stream the same way: it decodes the replay with the protocol's projection, records the response and builds the turn. The text and calls come from the replay, so the turn always says what later requests send back. check, when set, sees the decoded text and calls first and can refuse a response whose finish reason disagrees with them.
func (options Options) Turn(protocol core.Protocol, response Response, check func(text string, calls []core.Call) error) (core.Turn, error) {
	text, calls, err := projection.For(protocol).Decode(response.Replay)
	if err != nil {
		return core.Turn{}, err
	}
	if check != nil {
		if err = check(text, calls); err != nil {
			return core.Turn{}, err
		}
	}
	raw := response.Raw
	if raw == nil {
		if raw, err = Record(response.ReasonKey, response.Reason, response.Replay, response.IgnoredDeltas); err != nil {
			return core.Turn{}, err
		}
	}
	return core.Turn{Protocol: protocol, Provider: options.ProviderName, Model: options.Model, Effort: options.Effort, ResponseID: response.ID, Text: text, Calls: calls, Raw: raw, Replay: response.Replay, Usage: response.Usage}, nil
}
