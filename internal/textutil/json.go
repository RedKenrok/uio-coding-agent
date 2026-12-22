package textutil

import (
	"bytes"
	"encoding/json"
)

// EncodeJSON is the one JSON encoder for stored and replayed payloads. Disabling HTML escaping everywhere keeps provider replay byte-identical, whichever path wrote the value.
func EncodeJSON(value any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	// Encoder always appends a newline, which is not part of the value.
	return bytes.TrimSuffix(buffer.Bytes(), []byte("\n")), nil
}
