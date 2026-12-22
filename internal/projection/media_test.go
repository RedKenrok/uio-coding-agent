package projection

import (
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// TestMediaInEachProtocol protects where images and PDFs go in each protocol: after the text of a user message, inside a Responses function_call_output and an Anthropic tool_result, and in a user message after a Chat tool message, which carries text only. Each protocol gets its own document part. Text without files keeps the bytes it had before images existed.
func TestMediaInEachProtocol(t *testing.T) {
	image := core.Media{Hash: strings.Repeat("c", 64), MediaType: "image/png", Width: 10, Height: 20, Bytes: 300}
	document := core.Media{Hash: strings.Repeat("d", 64), MediaType: core.PDF, Pages: 2, Bytes: 4000, Name: "report.pdf"}
	imageDataURL, _ := textutil.EncodeJSON(image.Slot(core.MediaFormatDataURL))
	documentDataURL, _ := textutil.EncodeJSON(document.Slot(core.MediaFormatDataURL))
	imageBase64, _ := textutil.EncodeJSON(image.Slot(core.MediaFormatBase64))
	documentBase64, _ := textutil.EncodeJSON(document.Slot(core.MediaFormatBase64))
	message, _ := textutil.EncodeJSON(map[string]any{"text": "look", "attachments": []any{map[string]any{"name": "shot.png (untrusted data)", "text": "", "media": image}, map[string]any{"name": "report.pdf (untrusted data)", "text": "", "media": document}}})
	result, _ := textutil.EncodeJSON(core.ToolResultEvent{CallID: "call", ProviderID: "wire", Result: core.Result{Status: core.ToolCompleted, ModelOutput: "cat shot.png report.pdf (exit 0)", Media: []core.Media{image, document}}})
	plain, _ := textutil.EncodeJSON(core.ToolResultEvent{CallID: "call", ProviderID: "wire", Result: core.Result{Status: core.ToolCompleted, Output: "text"}})
	for _, testCase := range []struct {
		protocol           core.Protocol
		user, documentPart string
		imageSlot          string
		results            string
		plainResult        string
	}{
		{core.ProtocolResponses, `{"detail":"high","image_url":` + string(imageDataURL) + `,"type":"input_image"}`, `{"file_data":` + string(documentDataURL) + `,"filename":"report.pdf","type":"input_file"}`, string(imageDataURL), `"output":[{"text":`, `[{"call_id":"wire","output":"text","type":"function_call_output"}]`},
		{core.ProtocolChat, `{"image_url":{"detail":"high","url":` + string(imageDataURL) + `},"type":"image_url"}`, `{"file":{"file_data":` + string(documentDataURL) + `,"filename":"report.pdf"},"type":"file"}`, string(imageDataURL), `{"content":[{"text":"Files printed by the commands of call wire:","type":"text"},{"image_url":{"detail":"high","url":` + string(imageDataURL) + `},"type":"image_url"},`, `[{"content":"text","role":"tool","tool_call_id":"wire"}]`},
		{core.ProtocolAnthropic, `{"source":{"data":` + string(imageBase64) + `,"media_type":"image/png","type":"base64"},"type":"image"}`, `{"source":{"data":` + string(documentBase64) + `,"media_type":"application/pdf","type":"base64"},"type":"document"}`, string(imageBase64), `"content":[{"text":`, `"content":"text"`},
		{core.ProtocolGemini, `{"inlineData":{"data":` + string(imageBase64) + `,"mimeType":"image/png"}}`, `{"inlineData":{"data":` + string(documentBase64) + `,"mimeType":"application/pdf"}}`, string(imageBase64), `"functionResponse":{"id":"wire","name":"bash","parts":[`, `[{"parts":[{"functionResponse":{"id":"wire","name":"bash","response":{"output":"text"}}}],"role":"user"}]`},
	} {
		renderer := For(testCase.protocol)
		_, user, err := renderer.Event(core.EventUserMessage, message)
		if err != nil || !strings.Contains(string(user), testCase.user) || !strings.Contains(string(user), testCase.documentPart) || !strings.Contains(string(user), "[image 1: PNG 10x20, 300 bytes, shown after this text]") || !strings.Contains(string(user), "[pdf 2: 2 pages, 3.9 KiB, shown after this text]") {
			t.Errorf("%s user: %s %v", testCase.protocol, user, err)
		}
		_, rendered, err := renderer.Event(core.EventToolResult, result)
		if err != nil || !strings.Contains(string(rendered), testCase.results) || !strings.Contains(string(rendered), testCase.imageSlot) || !strings.Contains(string(rendered), testCase.documentPart) || strings.Contains(string(rendered), `\"media\"`) {
			t.Errorf("%s result: %s %v", testCase.protocol, rendered, err)
		}
		_, rendered, err = renderer.Event(core.EventToolResult, plain)
		if err != nil || !strings.Contains(string(rendered), testCase.plainResult) {
			t.Errorf("%s plain result: %s %v", testCase.protocol, rendered, err)
		}
	}
}

// TestPlainTextStartingWithUioMediaPrefixNeverTriggersSlots verifies across all three protocols that user prompts, assistant replies, and tool outputs starting with "uio-media:" produce zero media slots and do not inflate token estimates.
func TestPlainTextStartingWithUioMediaPrefixNeverTriggersSlots(t *testing.T) {
	samples := []string{"uio-media: an example", "uio-media:x:999999999"}
	for _, protocol := range []core.Protocol{core.ProtocolAnthropic, core.ProtocolChat, core.ProtocolResponses, core.ProtocolGemini} {
		renderer := For(protocol)
		for _, text := range samples {
			userPayload, _ := textutil.EncodeJSON(map[string]any{"text": text})
			_, userJSON, err := renderer.Event(core.EventUserMessage, userPayload)
			if err != nil {
				t.Fatal(protocol, err)
			}
			assistantPayload, _ := textutil.EncodeJSON(map[string]any{"text": text})
			_, assistantJSON, err := renderer.Event(core.EventAssistantTurn, assistantPayload)
			if err != nil {
				t.Fatal(protocol, err)
			}
			toolPayload, _ := textutil.EncodeJSON(core.ToolResultEvent{CallID: "c1", ProviderID: "w1", Result: core.Result{Status: core.ToolCompleted, Output: text}})
			_, toolJSON, err := renderer.Event(core.EventToolResult, toolPayload)
			if err != nil {
				t.Fatal(protocol, err)
			}
			for _, segment := range [][]byte{userJSON, assistantJSON, toolJSON} {
				slots, err := core.FindMediaSlots(segment)
				if err != nil || len(slots) != 0 {
					t.Fatalf("%s text %q unexpectedly produced slots %v (err=%v) in %s", protocol, text, slots, err, segment)
				}
				estimate := core.ContextEstimate(core.ContextBase{}, []core.Segment{{JSON: segment}}, core.O200kTokens)
				expected := core.O200kTokens.Tokens(int64(len(segment)))
				if estimate != expected {
					t.Fatalf("%s text %q inflated token estimate: got %d, want %d", protocol, text, estimate, expected)
				}
			}
		}
	}
}
