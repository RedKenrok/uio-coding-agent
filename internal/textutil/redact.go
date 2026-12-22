package textutil

import (
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
)

// credentialURL finds URLs of any scheme, such as https or postgres, which can carry user info and query tokens.
var credentialURL = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://[^\s"'<>]+`)

// credentialHeader finds an Authorization header line in pasted logs or command output.
var credentialHeader = regexp.MustCompile(`(?i)authorization\s*:\s*[^"'\r\n]*`)

// credentialAssignment finds KEY=value assignments whose name looks like a credential and keeps the name so the text stays readable.
var credentialAssignment = regexp.MustCompile(`(?i)([a-z_]*(?:api_?key|token|password|secret|authorization)[a-z_]*\s*=\s*)("[^"]*"|'[^']*'|[^\s;]+)`)

// secretParameters are parts of URL query parameter names that usually carry a credential, such as access_token, api_key, X-Amz-Signature or code in a sign-in redirect.
var secretParameters = []string{"token", "key", "sig", "secret", "auth", "code", "password"}

// environmentSecrets are the values of uio's own environment that look like credentials. The environment does not change while uio runs, so it is read once per process instead of on every line.
var environmentSecrets = sync.OnceValue(func() []string { return secretValues(os.Environ()) })

// secretValues returns the values of an environment, as NAME=value items, that look like credentials: the value of a credential-like name, and the password in the user info of a URL.
func secretValues(environment []string) []string {
	var values []string
	for _, item := range environment {
		name, value, ok := strings.Cut(item, "=")
		if !ok {
			continue
		}
		if CredentialName(name) && worthRedacting(value) {
			values = append(values, value)
		}
		// A connection string such as DATABASE_URL holds its password in the user info of a URL.
		if parsed, err := url.Parse(value); err == nil && parsed.User != nil {
			if password, set := parsed.User.Password(); set && worthRedacting(password) {
				values = append(values, password)
			}
		}
	}
	return values
}

// Redact hides credentials in untrusted text before it is shown or stored in diagnostics. The known secret values go first, before URL rewriting can split one across a match; longer values go before shorter ones so a secret that contains another is hidden whole. It then strips URL user info, and the query of a URL that carries a credential, common secret assignments, values of credential-like environment variables and Authorization headers. Values that worthRedacting skips, such as short words and numbers, stay, because replacing them would damage unrelated text.
func Redact(text string, secrets ...string) string {
	secrets = append(append([]string(nil), secrets...), environmentSecrets()...)
	sort.SliceStable(secrets, func(i, j int) bool { return len(secrets[i]) > len(secrets[j]) })
	for _, secret := range secrets {
		if worthRedacting(secret) {
			text = strings.ReplaceAll(text, secret, "[redacted]")
			for _, encoded := range secretEncodings(secret) {
				text = strings.ReplaceAll(text, encoded, "[redacted]")
			}
		}
	}
	text = credentialURL.ReplaceAllStringFunc(text, redactURL)
	text = credentialAssignment.ReplaceAllString(text, "${1}[redacted]")
	text = credentialHeader.ReplaceAllString(text, "Authorization: [redacted]")
	return redactKnownPatterns(text)
}

// redactURL removes the user info of a URL, and its query when the URL had user info or a query parameter whose name looks like a credential. A fragment, such as an anchor in a documentation link, stays.
func redactURL(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "[redacted URL]"
	}
	secret := parsed.User != nil
	for name := range parsed.Query() {
		lower := strings.ToLower(name)
		for _, part := range secretParameters {
			if strings.Contains(lower, part) {
				secret = true
			}
		}
	}
	if !secret {
		return raw
	}
	parsed.User = nil
	parsed.RawQuery = ""
	return parsed.String()
}
