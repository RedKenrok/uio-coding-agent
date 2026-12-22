package transport

import (
	"errors"
	"net/url"
	"regexp"

	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// endpointPattern matches addresses inside error text, which a client may wrap into its network errors.
var endpointPattern = regexp.MustCompile(`https?://[^\s"']+`)

// sanitizedCause retains the failure reason while removing endpoint and credential text, which can appear inside a client's wrapped network error.
func (options Options) sanitizedCause(err error) error {
	var endpoint *url.Error
	if errors.As(err, &endpoint) {
		err = endpoint.Err
	}
	message := endpointPattern.ReplaceAllString(err.Error(), "[provider endpoint]")
	secrets := []string{options.Key, options.URL}
	// A socket URL holds no secret: its path is the socket, which the error names on purpose, and its query is the API root.
	if parsed, parseErr := url.Parse(options.URL); parseErr == nil && parsed.Scheme != "unix" {
		if parsed.User != nil {
			secrets = append(secrets, parsed.User.Username())
			if password, ok := parsed.User.Password(); ok {
				secrets = append(secrets, password)
			}
		}
		for _, values := range parsed.Query() {
			secrets = append(secrets, values...)
		}
	}
	return errors.New(textutil.Redact(message, secrets...))
}
