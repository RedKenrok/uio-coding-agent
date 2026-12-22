package schema

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// maximumDepth limits how deeply arrays and objects may nest, as encoding/json does, so a hostile answer cannot exhaust the stack.
const maximumDepth = 10000

// decode reads one JSON value and keeps numbers as written, so enum values and answers keep their exact digits. It refuses an object that names a member twice: encoding/json would keep the last one, so the value checked would differ from the text printed, which holds both.
func decode(document []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(document))
	decoder.UseNumber()
	value, err := readValue(decoder, "", 0)
	if err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("text after the JSON value")
	}
	return value, nil
}

// readValue reads the next value from decoder. path names its position for an error, in jq notation.
func readValue(decoder *json.Decoder, path string, depth int) (any, error) {
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	delimiter, ok := token.(json.Delim)
	if !ok {
		return token, nil
	}
	if depth >= maximumDepth {
		return nil, fmt.Errorf("JSON nests more than %d levels deep", maximumDepth)
	}
	switch delimiter {
	case '{':
		object := map[string]any{}
		for decoder.More() {
			token, err := decoder.Token()
			if err != nil {
				return nil, err
			}
			// The decoder has already unescaped the name, so a name and its escaped spelling count as the same name.
			name, _ := token.(string)
			if _, seen := object[name]; seen {
				// The path is built from the answer's own member names, which may hold anything, so only the model's correction names it.
				return nil, &MismatchError{Rule: "duplicate member", public: "an object in the answer names the same member twice", detail: fmt.Sprintf("%s: the member %q appears twice", where(path), name), path: path, member: name}
			}
			if object[name], err = readValue(decoder, path+"."+name, depth+1); err != nil {
				return nil, err
			}
		}
		_, err = decoder.Token()
		return object, err
	case '[':
		array := []any{}
		for decoder.More() {
			element, err := readValue(decoder, fmt.Sprintf("%s[%d]", path, len(array)), depth+1)
			if err != nil {
				return nil, err
			}
			array = append(array, element)
		}
		_, err = decoder.Token()
		return array, err
	}
	return nil, fmt.Errorf("unexpected %v", delimiter)
}
