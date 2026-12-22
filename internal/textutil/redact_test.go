package textutil

import (
	"slices"
	"testing"
)

// TestCredentialNames checks which variable names count as credentials, including the parts KEY and PAT only as whole words.
func TestCredentialNames(t *testing.T) {
	for _, name := range []string{"OPENAI_API_KEY", "STRIPE_KEY", "GITHUB_PAT", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "NPM_TOKEN", "DB_PASSWORD", "GOOGLE_APPLICATION_CREDENTIALS", "MYAPIKEY"} {
		if !CredentialName(name) {
			t.Errorf("%s must count", name)
		}
	}
	for _, name := range []string{"LIBRARY_PATH", "PKG_CONFIG_PATH", "MONKEY", "KEYBOARD_LAYOUT", "HOME", "TERM"} {
		if CredentialName(name) {
			t.Errorf("%s must not count", name)
		}
	}
}

// TestEnvironmentSecrets checks that short and numeric values stay, so a TOKEN_TTL of 3600 does not hide every 3600, and that the password of a connection string counts.
func TestEnvironmentSecrets(t *testing.T) {
	values := secretValues([]string{"TOKEN_TTL=3600", "AUTH_TOKEN_TYPE=json", "FEATURE_SECRET=true", "STRIPE_KEY=sk_live_abcdefgh", "DATABASE_URL=postgres://app:hunter2hunter@db/main", "PATH=/usr/bin"})
	if !slices.Equal(values, []string{"sk_live_abcdefgh", "hunter2hunter"}) {
		t.Fatal(values)
	}
}

// TestRedactURLs checks that a URL keeps its anchor and ordinary query, and loses its user info and a query that carries a credential.
func TestRedactURLs(t *testing.T) {
	for _, testCase := range []struct{ text, want string }{
		{"see https://example.test/docs/guide.md#install-uio", "see https://example.test/docs/guide.md#install-uio"},
		{"https://example.test/search?q=uio&page=2", "https://example.test/search?q=uio&page=2"},
		{"https://example.test/cb?code=abc123&state=x#done", "https://example.test/cb#done"},
		{"https://example.test/file?X-Amz-Signature=deadbeef", "https://example.test/file"},
		{"postgres://app:hunter2hunter@db.internal/main?sslmode=require", "postgres://db.internal/main"},
	} {
		if got := Redact(testCase.text); got != testCase.want {
			t.Errorf("%q: got %q, want %q", testCase.text, got, testCase.want)
		}
	}
}

// TestRedactSkipsOrdinaryValues checks that a value passed as a secret is replaced only when it is long enough and not a number or a boolean.
func TestRedactSkipsOrdinaryValues(t *testing.T) {
	if got := Redact("port 3600, mode json, key sk_live_abcdefgh", "3600", "json", "sk_live_abcdefgh"); got != "port 3600, mode json, key [redacted]" {
		t.Fatal(got)
	}
}
