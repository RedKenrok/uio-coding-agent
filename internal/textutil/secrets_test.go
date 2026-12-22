package textutil

import (
	"encoding/base64"
	"net/url"
	"slices"
	"strings"
	"testing"
)

// TestRedactSecrets protects the replacement in command output: each value becomes its variable's name, a value inside a longer one is not split, and short values and numbers stay, because they appear in unrelated output.
func TestRedactSecrets(t *testing.T) {
	secrets := []Secret{{Name: "SHORT", Value: "abcdefgh"}, {Name: "LONG", Value: "abcdefgh-ijklmnop"}, {Name: "PORT", Value: "54321098"}, {Name: "TINY", Value: "abc"}}
	got := RedactSecrets("key=abcdefgh-ijklmnop other=abcdefgh port=54321098 abc", secrets)
	if want := "key=[redacted LONG] other=[redacted SHORT] port=54321098 abc"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// TestRedactSecretsCatchesEncodedAndKnownTokens verifies that base64-encoded and URL-encoded forms of runtime secrets, PEM private key blocks, and standard provider/cloud/GitHub tokens are redacted.
func TestRedactSecretsCatchesEncodedAndKnownTokens(t *testing.T) {
	rawSecret := "my-super+secret/value=1"
	secrets := []Secret{{Name: "APP_SECRET", Value: rawSecret}}
	encodedBase64 := base64.StdEncoding.EncodeToString([]byte(rawSecret))
	encodedURL := url.QueryEscape(rawSecret)
	input := strings.Join([]string{
		"b64=" + encodedBase64,
		"url=" + encodedURL,
		"openai=sk-proj-1234567890abcdefghijklmnop",
		"anthropic=sk-ant-api03-1234567890abcdefghij",
		"gemini=AIzaSyAbCdEfGhIjKlMnOpQrStUvWxYz0123456",
		"github=ghp_1234567890abcdefghijklmnopqrstuvwxyz",
		"aws=AKIAIOSFODNN7EXAMPLE",
		"-----BEGIN OPENSSH PRIVATE KEY-----\nabcdef123456\n-----END OPENSSH PRIVATE KEY-----",
	}, "\n")
	got := RedactSecrets(input, secrets)
	for _, leaked := range []string{rawSecret, encodedBase64, encodedURL, "sk-proj-", "sk-ant-", "AIzaSy", "ghp_", "AKIAIOSFODNN7EXAMPLE", "abcdef123456"} {
		if strings.Contains(got, leaked) {
			t.Errorf("leaked %q in:\n%s", leaked, got)
		}
	}
	if !strings.Contains(got, "b64=[redacted APP_SECRET]") || !strings.Contains(got, "url=[redacted APP_SECRET]") || !strings.Contains(got, "[redacted private key]") || !strings.Contains(got, "[redacted secret]") {
		t.Errorf("missing expected redaction placeholders:\n%s", got)
	}
}

// TestEnvFileSecrets protects the reading of .env files: export, quotes and trailing comments are handled, and comments, short values, numbers and booleans are not taken as secrets.
func TestEnvFileSecrets(t *testing.T) {
	content := "# comment\nAPI_TOKEN=tok-1234567890\nexport DB_PASSWORD=\"pa ss word\"\nNAME='single-quoted'\nPORT=8080\nDEBUG=true\nSHORT=abc\nURL=https://example.com/x # note\nnot a line\n"
	var got []string
	for _, secret := range EnvFileSecrets(content) {
		got = append(got, secret.Name+"="+secret.Value)
	}
	want := []string{"API_TOKEN=tok-1234567890", "DB_PASSWORD=pa ss word", "NAME=single-quoted", "URL=https://example.com/x"}
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
