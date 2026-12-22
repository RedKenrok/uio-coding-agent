package projection

import (
	"bytes"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// TestSkillRegistryStaysLocal protects the privacy of the local skill catalog: no protocol renders the catalog fields of a user message into the request.
func TestSkillRegistryStaysLocal(t *testing.T) {
	payload := []byte(`{"text":"Ordinary request","skill_catalog":[{"name":"PRIVATE NAME","description":"PRIVATE DESCRIPTION","path":"/private/SKILL.md","disable_model_invocation":true}]}`)
	for _, protocol := range []string{"openai-responses", "openai-chat", "anthropic", "gemini"} {
		t.Run(protocol, func(t *testing.T) {
			role, rendered, err := For(core.Protocol(protocol)).Event(core.EventUserMessage, payload)
			if err != nil || role != "user" || !bytes.Contains(rendered, []byte("Ordinary request")) {
				t.Fatal(role, string(rendered), err)
			}
			for _, hidden := range []string{"PRIVATE", "/private", "skill_catalog", "disable_model_invocation"} {
				if bytes.Contains(rendered, []byte(hidden)) {
					t.Fatal("local registry leaked", string(rendered))
				}
			}
		})
	}
}
