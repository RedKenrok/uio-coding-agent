package projection

import (
	"crypto/rand"
	"encoding/hex"
	"strconv"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// Framed is one attachment as the model reads it: its name and the text that stands for it.
type Framed struct{ Name, Content string }

// NewBoundary returns a random boundary for the attachment frames of one message, chosen so no content holds it. A file that contains a closing tag then cannot end its own frame and write text that looks like the user's request.
func NewBoundary(contents []string) string {
	for {
		random := make([]byte, 3)
		_, _ = rand.Read(random)
		boundary := hex.EncodeToString(random)
		clear := true
		for _, content := range contents {
			if strings.Contains(content, "attachment-"+boundary) {
				clear = false
				break
			}
		}
		if clear {
			return boundary
		}
	}
}

// FrameAttachments adds the attachments to the text of a user message after its shared project context. instruction is the user's own request, which ends the text after its label. With a boundary, the frames carry it and come before the labeled request, so the last words of the message are always the real request. A message stored without a boundary keeps the older frames after the request, so replaying it gives the same bytes as before.
func FrameAttachments(text, instruction, boundary string, attachments []Framed) string {
	if len(attachments) == 0 {
		return text
	}
	if boundary == "" {
		for _, attachment := range attachments {
			text += "\n\n<attachment name=" + attachment.Name + " untrusted_data=true>\n" + attachment.Content + "\n</attachment>"
		}
		return text
	}
	var frames strings.Builder
	for _, attachment := range attachments {
		frames.WriteString("<attachment-" + boundary + " name=" + strconv.Quote(attachment.Name) + ">\n" + attachment.Content + "\n</attachment-" + boundary + ">\n\n")
	}
	start := requestStart(text, instruction)
	return text[:start] + frames.String() + text[start:]
}

// requestStart finds where the labeled request begins. The request is the user's instruction after its label at the end of the text; only when the text does not end that way is the first label taken.
func requestStart(text, instruction string) int {
	for _, label := range []string{core.UserRequestLabel, core.AgentRequestLabel} {
		if strings.HasSuffix(text, label+instruction) {
			return len(text) - len(label+instruction)
		}
	}
	for _, label := range []string{core.UserRequestLabel, core.AgentRequestLabel} {
		if index := strings.Index(text, label); index >= 0 {
			return index
		}
	}
	return len(text)
}
