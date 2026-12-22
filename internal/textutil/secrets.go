package textutil

import (
	"encoding/base64"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Secret is a value that must not reach the model or the stored conversation, with the name of the variable that holds it.
type Secret struct {
	Name  string
	Value string
}

// minimumSecret is the shortest value that is replaced. A shorter value, such as a port number or a user name, also appears in output that has nothing to do with the secret, and replacing it there would damage that output.
const minimumSecret = 8

// pemPrivateKey matches multi-line PEM private key blocks so accidental private key dumps are never sent to a provider or stored.
var pemPrivateKey = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)

// knownSecretTokens match standard provider, cloud and GitHub credential formats that should be redacted even when they did not originate from the process environment or a hidden .env file.
var knownSecretTokens = []*regexp.Regexp{
	regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{20,}\b`),
	regexp.MustCompile(`\bsk-(?:proj-|svcacct-|admin-)?[A-Za-z0-9_-]{20,}\b`),
	regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}\b`),
	regexp.MustCompile(`\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{30,}\b`),
	regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{30,}\b`),
	regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`),
}

// redactKnownPatterns replaces PEM private keys and standard provider or cloud credential token formats with fixed placeholders.
func redactKnownPatterns(text string) string {
	text = pemPrivateKey.ReplaceAllString(text, "[redacted private key]")
	for _, pattern := range knownSecretTokens {
		text = pattern.ReplaceAllString(text, "[redacted secret]")
	}
	return text
}

// secretEncodings returns URL-encoded and base64-encoded variants of value that differ from value itself, so a command that prints an encoded runtime secret still gets redacted.
func secretEncodings(value string) []string {
	var variants []string
	add := func(candidate string) {
		if candidate == "" || candidate == value || len(candidate) < minimumSecret {
			return
		}
		for _, existing := range variants {
			if existing == candidate {
				return
			}
		}
		variants = append(variants, candidate)
	}
	add(url.QueryEscape(value))
	add(base64.StdEncoding.EncodeToString([]byte(value)))
	add(base64.RawStdEncoding.EncodeToString([]byte(value)))
	return variants
}

// RedactSecrets replaces every value in text (and its URL-encoded and base64-encoded forms) with "[redacted NAME]", so the reader still sees that a value was there and which variable held it. Longer values go first, so a value that contains another is replaced whole. Standard PEM private key blocks and well-known token prefixes are redacted afterward.
func RedactSecrets(text string, secrets []Secret) string {
	if len(secrets) > 0 {
		ordered := append([]Secret(nil), secrets...)
		sort.SliceStable(ordered, func(i, j int) bool { return len(ordered[i].Value) > len(ordered[j].Value) })
		for _, secret := range ordered {
			if !worthRedacting(secret.Value) {
				continue
			}
			replacement := "[redacted " + secret.Name + "]"
			text = strings.ReplaceAll(text, secret.Value, replacement)
			for _, encoded := range secretEncodings(secret.Value) {
				text = strings.ReplaceAll(text, encoded, replacement)
			}
		}
	}
	return redactKnownPatterns(text)
}

// worthRedacting skips values that are too short, numbers and booleans, which are settings rather than secrets and appear everywhere.
func worthRedacting(value string) bool {
	if len(value) < minimumSecret || value == "true" || value == "false" {
		return false
	}
	_, err := strconv.ParseFloat(value, 64)
	return err != nil
}

// CredentialName reports whether a variable name looks like it holds a credential, by the rule Redact uses for uio's own environment. KEY and PAT (a personal access token) count only as whole parts between underscores, so STRIPE_KEY and GITHUB_PAT count, but LIBRARY_PATH and MONKEY do not.
func CredentialName(name string) bool {
	upper := strings.ToUpper(name)
	for _, fragment := range []string{"TOKEN", "SECRET", "PASSWORD", "PASSWD", "CREDENTIAL", "APIKEY", "API_KEY"} {
		if strings.Contains(upper, fragment) {
			return true
		}
	}
	for part := range strings.SplitSeq(upper, "_") {
		if part == "KEY" || part == "PAT" {
			return true
		}
	}
	return false
}

// EnvFileSecrets reads the KEY=value lines of a .env file, with an optional "export " in front and the value optionally in quotes. Comments, blank lines and other lines are skipped, and so are values RedactSecrets would not replace.
func EnvFileSecrets(content string) []Secret {
	var secrets []Secret
	for line := range strings.Lines(content) {
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "export "))
		name, value, found := strings.Cut(line, "=")
		name = strings.TrimSpace(name)
		if !found || name == "" || strings.HasPrefix(name, "#") || strings.ContainsAny(name, " \t") {
			continue
		}
		value = strings.TrimSpace(value)
		if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
			value = value[1 : len(value)-1]
		} else if comment := strings.Index(value, " #"); comment >= 0 {
			value = strings.TrimSpace(value[:comment])
		}
		if worthRedacting(value) {
			secrets = append(secrets, Secret{Name: name, Value: value})
		}
	}
	return secrets
}
