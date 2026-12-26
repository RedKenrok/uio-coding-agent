package core

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// StartValue is a setting that a flag chose when the conversation started, so it applies to every later prompt of the conversation. Flag names that flag, such as "--network" or "--set", so uio can show the value the way the user gave it.
type StartValue struct {
	Key   string `json:"key"`
	Value any    `json:"value"`
	Flag  string `json:"flag"`
}

// startValueWidth is the most characters of a --set value that Argument shows. A command or a list can be long, and "uio settings get KEY" shows it in full.
const startValueWidth = 60

// Argument is the value as a command-line argument, such as "--max-steps 5" or "--set tools.output_tokens=4000". A long --set value is shortened. The user can have typed anything, so secrets and control characters are removed. Only the value is searched for secrets, because a key such as tools.output_tokens in front of a number looks like one.
func (start StartValue) Argument() string {
	text := textutil.Clean(textutil.Redact(StartValueText(start.Value)))
	switch start.Flag {
	case "--quiet", "--verbose":
		return start.Flag
	case "--tools":
		// The bare flag means on.
		if start.Value == true {
			return start.Flag
		}
		return start.Flag + "=off"
	case "--network":
		// The bare flag means the proxy network.
		if text == "proxy" {
			return start.Flag
		}
		return start.Flag + "=" + text
	case "--set":
		if characters := []rune(text); len(characters) > startValueWidth {
			text = string(characters[:startValueWidth]) + "..."
		}
		// A key with quotes, such as that of a model record, needs quotes around the whole assignment.
		if textutil.ShellQuote(start.Key) != start.Key {
			return "--set " + textutil.ShellQuote(start.Key+"="+text)
		}
		return "--set " + start.Key + "=" + textutil.ShellQuote(text)
	}
	return start.Flag + " " + text
}

// StartValueText writes the value of a start value as a user would type it. A value that was stored as JSON holds every number as a floating-point number, so a whole number is written without a fraction or an exponent.
func StartValueText(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case float64:
		if typed == math.Trunc(typed) && math.Abs(typed) < 1<<53 {
			return strconv.FormatInt(int64(typed), 10)
		}
		return strconv.FormatFloat(typed, 'f', -1, 64)
	case []any:
		items := make([]string, 0, len(typed))
		for _, item := range typed {
			items = append(items, StartValueText(item))
		}
		return strings.Join(items, ",")
	case map[string]any:
		encoded, err := json.Marshal(typed)
		if err == nil {
			return string(encoded)
		}
	}
	return fmt.Sprint(value)
}

// RedactedStartValues returns a copy of values without the secrets that textutil.Redact recognizes, for output outside the local store. The result is never nil, so its JSON form is always a list.
func RedactedStartValues(values []StartValue) []StartValue {
	redacted := make([]StartValue, 0, len(values))
	for _, value := range values {
		value.Value = redactValue(value.Value)
		redacted = append(redacted, value)
	}
	return redacted
}

// redactValue redacts every text inside a start value.
func redactValue(value any) any {
	switch typed := value.(type) {
	case string:
		return textutil.Redact(typed)
	case []any:
		items := make([]any, 0, len(typed))
		for _, item := range typed {
			items = append(items, redactValue(item))
		}
		return items
	case map[string]any:
		entries := make(map[string]any, len(typed))
		for name, entry := range typed {
			entries[name] = redactValue(entry)
		}
		return entries
	}
	return value
}
