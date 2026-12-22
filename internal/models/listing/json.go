package listing

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
)

// validateJSON rejects ambiguous documents before any field is selected: duplicate keys (even in metadata that is otherwise ignored), excessive nesting and trailing data. Two parsers could read a duplicated key differently, so refusing them keeps the stored listing unambiguous.
func validateJSON(raw []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value func(int) error
	value = func(depth int) error {
		if depth > 24 {
			return errors.New("model metadata exceeds JSON depth limit")
		}
		token, err := decoder.Token()
		if err != nil {
			return errors.New("invalid model metadata JSON")
		}
		delimiter, container := token.(json.Delim)
		if !container {
			return nil
		}
		seen := map[string]bool{}
		for decoder.More() {
			if delimiter == '{' {
				key, err := decoder.Token()
				if err != nil {
					return errors.New("invalid model metadata key")
				}
				name, ok := key.(string)
				if !ok || seen[name] {
					return errors.New("duplicate model metadata key")
				}
				seen[name] = true
			}
			if err := value(depth + 1); err != nil {
				return err
			}
		}
		closing, err := decoder.Token()
		if err != nil || (delimiter == '{' && closing != json.Delim('}')) || (delimiter == '[' && closing != json.Delim(']')) {
			return errors.New("invalid model metadata container")
		}
		return nil
	}
	if err := value(0); err != nil {
		return err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return errors.New("model metadata contains trailing data")
	}
	return nil
}
