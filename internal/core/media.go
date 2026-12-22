package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// PDF is the media type of a PDF document.
const PDF = "application/pdf"

// Media is an image or PDF document the model reads: a file attached to a prompt or the output of a command that printed one. Events and stored request segments refer to it by the SHA-256 of its bytes, and the bytes are stored once per hash, so a file that every later request resends, or that two conversations share, takes its space once.
type Media struct {
	Hash      string `json:"sha256"`
	MediaType string `json:"media_type"`
	// Width and Height are an image's pixel size; Pages is a document's page count.
	Width  int `json:"width,omitempty"`
	Height int `json:"height,omitempty"`
	Pages  int `json:"pages,omitempty"`
	Bytes  int `json:"bytes"`
	// OriginalWidth and OriginalHeight are the size an image had before uio shrank it, so the model and the history can tell that positions refer to the smaller image.
	OriginalWidth  int `json:"original_width,omitempty"`
	OriginalHeight int `json:"original_height,omitempty"`
	// SeenWidth and SeenHeight are the size the provider scales a stored image to before the model reads it, set when that differs from the stored size.
	SeenWidth  int `json:"seen_width,omitempty"`
	SeenHeight int `json:"seen_height,omitempty"`
	// Tokens is the input the file costs on the model it entered the conversation for: by the provider's documented rule for an image, by a measured cost per page for a document.
	Tokens int64 `json:"tokens,omitempty"`
	// Name is the file name a document is sent under, because both providers ask for one. Images are sent without a name.
	Name string `json:"name,omitempty"`
	// Data holds the bytes on their way from the file or the command to the store. Stored payloads never carry them.
	Data []byte `json:"-"`
}

// IsDocument reports a PDF, which every protocol sends as a file part rather than an image part.
func (media Media) IsDocument() bool { return media.MediaType == PDF }

// Kind names the media in the lines that stand for it: "image" or "pdf".
func (media Media) Kind() string {
	if media.IsDocument() {
		return "pdf"
	}
	return "image"
}

// mediaReference starts the legacy string reference for stored media. New segments write a structured MediaSlot object instead so plain text can never collide with attachment fields.
const mediaReference = "uio-media:"

// Media slot encoding formats.
const (
	// MediaFormatBase64 expands to raw base64 bytes (Anthropic source.data).
	MediaFormatBase64 = "base64"
	// MediaFormatDataURL expands to a data:<media_type>;base64,<bytes> URL (OpenAI image_url and file_data).
	MediaFormatDataURL = "data_url"
)

// MediaPlaceholder holds the metadata inside a structural attachment placeholder written by renderers.
type MediaPlaceholder struct {
	Hash   string `json:"sha256"`
	Tokens int64  `json:"tokens"`
	Format string `json:"format"`
}

// MediaSlot is the structural JSON object written by renderers into attachment fields so plain user, assistant, or tool strings can never be mistaken for attachments.
type MediaSlot struct {
	Marker MediaPlaceholder `json:"$uio_media"`
}

// LocatedMediaSlot describes one structural attachment placeholder found in rendered JSON along with the exact byte range to replace with the encoded JSON string.
type LocatedMediaSlot struct {
	Start  int
	End    int
	Hash   string
	Tokens int64
	Format string
}

// Slot returns the structural placeholder object for this file in a rendered request.
func (media Media) Slot(format string) MediaSlot {
	return MediaSlot{
		Marker: MediaPlaceholder{
			Hash:   media.Hash,
			Tokens: media.EstimatedTokens(),
			Format: format,
		},
	}
}

// Reference returns the legacy string reference for this file.
func (media Media) Reference() string {
	return fmt.Sprintf("%s%s:%d", mediaReference, media.Hash, media.EstimatedTokens())
}

// EstimatedTokens is the recorded cost of the file, or an estimate from its size when none was recorded.
func (media Media) EstimatedTokens() int64 {
	switch {
	case media.Tokens > 0:
		return media.Tokens
	case media.IsDocument():
		return DocumentTokens(media.Pages)
	}
	return ImageTokens(media.Width, media.Height)
}

// Describe names the file for history and for the model's text, such as "JPEG 2576x1449, 489 KiB, shrunk from 5120x2880" or "3 pages, 212 KiB". A model that reports a position in an image needs the size it saw, so a shrunk image names its original size and an image the provider scales names the size the model sees.
func (media Media) Describe() string {
	if media.IsDocument() {
		pages := "1 page"
		if media.Pages != 1 {
			pages = fmt.Sprintf("%d pages", media.Pages)
		}
		return pages + ", " + textutil.Size(int64(media.Bytes))
	}
	format := map[string]string{"image/png": "PNG", "image/jpeg": "JPEG", "image/gif": "GIF", "image/webp": "WebP"}[media.MediaType]
	text := fmt.Sprintf("%s %dx%d, %s", format, media.Width, media.Height, textutil.Size(int64(media.Bytes)))
	if media.OriginalWidth > 0 {
		text += fmt.Sprintf(", shrunk from %dx%d", media.OriginalWidth, media.OriginalHeight)
	}
	if media.SeenWidth > 0 {
		text += fmt.Sprintf(", the model sees %dx%d", media.SeenWidth, media.SeenHeight)
	}
	return text
}

// An image entering a conversation records its tokens by the model's own rule. These constants estimate an image without them, by the Anthropic vision guide, which costs the most of the documented providers: one token per 28 by 28 pixel patch, after the image is scaled down to fit a 2,576 pixel long edge, and at most 4,784 tokens.
const (
	imagePatch     = 28
	imageLongEdge  = 2576
	imageMaxTokens = 4784
)

// ImageTokens estimates the input tokens of an image of the given pixel size.
func ImageTokens(width, height int) int64 {
	if width <= 0 || height <= 0 {
		return 0
	}
	if long := max(width, height); long > imageLongEdge {
		width, height = max(width*imageLongEdge/long, 1), max(height*imageLongEdge/long, 1)
	}
	patches := int64((width+imagePatch-1)/imagePatch) * int64((height+imagePatch-1)/imagePatch)
	return min(patches, imageMaxTokens)
}

// documentPageTokens is the estimated input of one PDF page. Both providers send the model each page's text and an image of the page. Measured pages of text, tables and scans cost 1,556 to 2,064 tokens on Claude and up to 2,210 on GPT-6, so the estimate stays above them: an estimate that is too high only starts compaction early, while one that is too low lets a request overflow the window.
const documentPageTokens = 2500

// DocumentTokens estimates the input tokens of a PDF with the given page count.
func DocumentTokens(pages int) int64 { return int64(max(pages, 0)) * documentPageTokens }

// mediaSlotMarker is the JSON key of a structural media placeholder.
var mediaSlotMarker = []byte(`"$uio_media"`)

// legacyMediaMarker is the prefix of legacy string media references.
var legacyMediaMarker = []byte(`"` + mediaReference)

// FindMediaSlots walks rendered JSON structurally and returns every attachment placeholder (both new MediaSlot objects and legacy uio-media: references inside protocol attachment fields) in byte order. Plain text strings in prompts, assistant replies, or tool outputs are never matched.
func FindMediaSlots(rendered []byte) ([]LocatedMediaSlot, error) {
	if !bytes.Contains(rendered, mediaSlotMarker) && !bytes.Contains(rendered, legacyMediaMarker) {
		return nil, nil
	}
	var slots []LocatedMediaSlot
	scanner := jsonScanner{data: rendered}
	scanner.skipSpace()
	if scanner.position >= len(rendered) {
		return nil, nil
	}
	if err := scanner.scanValue("", "", &slots); err != nil {
		return nil, err
	}
	return slots, nil
}

// jsonScanner walks JSON values while tracking exact byte offsets and enclosing object keys.
type jsonScanner struct {
	data     []byte
	position int
}

// skipSpace advances past JSON whitespace.
func (scanner *jsonScanner) skipSpace() {
	for scanner.position < len(scanner.data) {
		switch scanner.data[scanner.position] {
		case ' ', '\t', '\n', '\r':
			scanner.position++
		default:
			return
		}
	}
}

// scanValue parses one JSON value starting at scanner.position and appends any structural media slots to slots.
func (scanner *jsonScanner) scanValue(parentKey, grandparentKey string, slots *[]LocatedMediaSlot) error {
	scanner.skipSpace()
	if scanner.position >= len(scanner.data) {
		return errors.New("unexpected end of JSON")
	}
	switch scanner.data[scanner.position] {
	case '{':
		return scanner.scanObject(parentKey, slots)
	case '[':
		return scanner.scanArray(parentKey, slots)
	case '"':
		start := scanner.position
		rawString, err := scanner.scanString()
		if err != nil {
			return err
		}
		if slot, ok := legacyMediaSlot(parentKey, grandparentKey, rawString, start, scanner.position); ok {
			*slots = append(*slots, slot)
		}
		return nil
	default:
		return scanner.scanPrimitive()
	}
}

// scanObject parses a JSON object. If it is a structural {"$uio_media":{...}} placeholder, it records the exact byte range of the object.
func (scanner *jsonScanner) scanObject(grandparentKey string, slots *[]LocatedMediaSlot) error {
	start := scanner.position
	scanner.position++ // skip '{'
	scanner.skipSpace()
	if scanner.position < len(scanner.data) && scanner.data[scanner.position] == '}' {
		scanner.position++
		return nil
	}
	memberCount := 0
	var firstKey string
	for {
		scanner.skipSpace()
		if scanner.position >= len(scanner.data) || scanner.data[scanner.position] != '"' {
			return errors.New("expected JSON object key")
		}
		key, err := scanner.scanString()
		if err != nil {
			return err
		}
		memberCount++
		if memberCount == 1 {
			firstKey = key
		}
		scanner.skipSpace()
		if scanner.position >= len(scanner.data) || scanner.data[scanner.position] != ':' {
			return errors.New("expected ':' after JSON object key")
		}
		scanner.position++
		if memberCount == 1 && firstKey == "$uio_media" {
			// Skip the placeholder value and check whether this object has only the $uio_media member.
			if err := scanner.skipValue(); err != nil {
				return err
			}
		} else {
			if err := scanner.scanValue(key, grandparentKey, slots); err != nil {
				return err
			}
		}
		scanner.skipSpace()
		if scanner.position >= len(scanner.data) {
			return errors.New("unterminated JSON object")
		}
		if scanner.data[scanner.position] == ',' {
			scanner.position++
			continue
		}
		if scanner.data[scanner.position] == '}' {
			scanner.position++
			if memberCount == 1 && firstKey == "$uio_media" {
				var wrapper MediaSlot
				if err := json.Unmarshal(scanner.data[start:scanner.position], &wrapper); err != nil {
					return errors.New("malformed media reference in request")
				}
				if !isValidHexHash(wrapper.Marker.Hash) || (wrapper.Marker.Format != MediaFormatBase64 && wrapper.Marker.Format != MediaFormatDataURL) {
					return errors.New("malformed media reference in request")
				}
				*slots = append(*slots, LocatedMediaSlot{
					Start:  start,
					End:    scanner.position,
					Hash:   wrapper.Marker.Hash,
					Tokens: max(wrapper.Marker.Tokens, 0),
					Format: wrapper.Marker.Format,
				})
			}
			return nil
		}
		return errors.New("expected ',' or '}' in JSON object")
	}
}

// scanArray parses a JSON array.
func (scanner *jsonScanner) scanArray(parentKey string, slots *[]LocatedMediaSlot) error {
	scanner.position++ // skip '['
	scanner.skipSpace()
	if scanner.position < len(scanner.data) && scanner.data[scanner.position] == ']' {
		scanner.position++
		return nil
	}
	for {
		if err := scanner.scanValue("", parentKey, slots); err != nil {
			return err
		}
		scanner.skipSpace()
		if scanner.position >= len(scanner.data) {
			return errors.New("unterminated JSON array")
		}
		if scanner.data[scanner.position] == ',' {
			scanner.position++
			continue
		}
		if scanner.data[scanner.position] == ']' {
			scanner.position++
			return nil
		}
		return errors.New("expected ',' or ']' in JSON array")
	}
}

// skipValue advances past one JSON value without inspecting it for slots.
func (scanner *jsonScanner) skipValue() error {
	var ignored []LocatedMediaSlot
	return scanner.scanValue("", "", &ignored)
}

// scanString reads and unquotes a JSON string literal starting at scanner.position.
func (scanner *jsonScanner) scanString() (string, error) {
	start := scanner.position
	scanner.position++ // skip opening '"'
	escaped := false
	for scanner.position < len(scanner.data) {
		ch := scanner.data[scanner.position]
		scanner.position++
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' {
			escaped = true
			continue
		}
		if ch == '"' {
			raw := scanner.data[start:scanner.position]
			if !bytes.ContainsRune(raw, '\\') {
				return string(raw[1 : len(raw)-1]), nil
			}
			var decoded string
			if err := json.Unmarshal(raw, &decoded); err != nil {
				return "", err
			}
			return decoded, nil
		}
	}
	return "", errors.New("unterminated JSON string")
}

// scanPrimitive advances past a JSON number, boolean, or null.
func (scanner *jsonScanner) scanPrimitive() error {
	for scanner.position < len(scanner.data) {
		switch scanner.data[scanner.position] {
		case ' ', '\t', '\n', '\r', ',', '}', ']':
			return nil
		default:
			scanner.position++
		}
	}
	return nil
}

// legacyMediaSlot matches a legacy "uio-media:<64hex>:<tokens>" string only when it sits inside a known protocol attachment field (data, url, image_url, or file_data). Plain text fields such as text, content, or output are never matched.
func legacyMediaSlot(parentKey, grandparentKey, value string, start, end int) (LocatedMediaSlot, bool) {
	if !strings.HasPrefix(value, mediaReference) {
		return LocatedMediaSlot{}, false
	}
	var format string
	switch parentKey {
	case "data":
		format = MediaFormatBase64
	case "image_url", "file_data":
		format = MediaFormatDataURL
	case "url":
		if grandparentKey != "image_url" {
			return LocatedMediaSlot{}, false
		}
		format = MediaFormatDataURL
	default:
		return LocatedMediaSlot{}, false
	}
	rest := strings.TrimPrefix(value, mediaReference)
	hash, tokenText, found := strings.Cut(rest, ":")
	if !found || !isValidHexHash(hash) {
		return LocatedMediaSlot{}, false
	}
	tokens, err := strconv.ParseInt(tokenText, 10, 64)
	if err != nil || tokens < 0 {
		return LocatedMediaSlot{}, false
	}
	return LocatedMediaSlot{Start: start, End: end, Hash: hash, Tokens: tokens, Format: format}, true
}

// isValidHexHash reports whether value is a 64-character lowercase SHA-256 hex digest.
func isValidHexHash(value string) bool {
	if len(value) != 64 {
		return false
	}
	for index := range len(value) {
		ch := value[index]
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') {
			return false
		}
	}
	return true
}

// referencedMediaTokens adds up the tokens of every structural media placeholder in rendered request bytes.
func referencedMediaTokens(rendered []byte) int64 {
	slots, err := FindMediaSlots(rendered)
	if err != nil {
		return 0
	}
	var total int64
	for _, slot := range slots {
		total += slot.Tokens
	}
	return total
}

// ReferencedHash reads the hash out of a legacy media reference, or reports false when text is not one.
func ReferencedHash(text string) (string, bool) {
	rest, found := strings.CutPrefix(text, mediaReference)
	if !found {
		return "", false
	}
	hash, _, found := strings.Cut(rest, ":")
	if !found || !isValidHexHash(hash) {
		return "", false
	}
	return hash, true
}
