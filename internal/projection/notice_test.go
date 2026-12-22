package projection

import (
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// TestNoticeOfAnyReasonRenders protects the open list of notice reasons: a reason no codec knows renders from its stored text and role in every protocol, and a system notice is refused when it carries files, which no protocol accepts outside a user message.
func TestNoticeOfAnyReasonRenders(t *testing.T) {
	expected := map[core.Protocol]map[core.NoticeRole]string{
		core.ProtocolChat:      {core.NoticeUser: `[{"content":"new text","role":"user"}]`, core.NoticeSystem: `[{"content":"new text","role":"system"}]`},
		core.ProtocolResponses: {core.NoticeUser: `[{"content":"new text","role":"user"}]`, core.NoticeSystem: `[{"content":"new text","role":"developer"}]`},
		core.ProtocolAnthropic: {core.NoticeUser: `[{"content":[{"text":"new text","type":"text"}],"role":"user"}]`, core.NoticeSystem: `[{"content":[{"text":"new text","type":"text"}],"role":"user"}]`},
		core.ProtocolGemini:    {core.NoticeUser: `[{"parts":[{"text":"new text"}],"role":"user"}]`, core.NoticeSystem: `[{"parts":[{"text":"new text"}],"role":"user"}]`},
	}
	for protocol, roles := range expected {
		for role, want := range roles {
			payload, err := textutil.EncodeJSON(core.Notice{Reason: "reason_added_later", Role: role, Text: "new text"})
			if err != nil {
				t.Fatal(err)
			}
			segmentRole, rendered, err := For(protocol).Event(core.EventNotice, payload)
			if err != nil || segmentRole != core.SegmentNotice || string(rendered) != want {
				t.Errorf("%s %s: %s %s %v", protocol, role, segmentRole, rendered, err)
			}
		}
		payload, err := textutil.EncodeJSON(core.Notice{Reason: "reason_added_later", Role: core.NoticeSystem, Text: "file", Media: []core.Media{{MediaType: "image/png"}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := For(protocol).Event(core.EventNotice, payload); err == nil {
			t.Errorf("%s rendered a system notice with a file", protocol)
		}
	}
}
