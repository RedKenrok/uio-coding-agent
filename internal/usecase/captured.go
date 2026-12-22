package usecase

import (
	"encoding/json"

	"github.com/RedKenrok/uio-coding-agent/internal/session"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// EncodeCaptured encodes a discovery context for the store to keep with a message. The store keeps it as opaque JSON, so that it does not depend on the session package.
func EncodeCaptured(captured session.Context) (json.RawMessage, error) {
	return textutil.EncodeJSON(captured)
}
