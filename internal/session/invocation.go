package session

import (
	"strings"
)

// SkillRequest returns the skill name when a prompt starts with a "/skill:name" command. Only a leading command is an invocation; quoted examples elsewhere in a prompt stay ordinary text.
func SkillRequest(prompt string) (string, bool) {
	fields := strings.Fields(prompt)
	if len(fields) == 0 || !strings.HasPrefix(fields[0], "/skill:") {
		return "", false
	}
	return strings.TrimPrefix(fields[0], "/skill:"), true
}
