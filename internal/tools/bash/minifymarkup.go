package bash

import "strings"

// rawText are the HTML elements whose content is not markup: a < inside a script is code, so the scanner must not read it as a tag.
var rawText = map[string]bool{"script": true, "style": true}

// keepsWhitespace are the HTML elements whose content shows every space and line break as written.
var keepsWhitespace = map[string]bool{"pre": true, "textarea": true, "script": true, "style": true}

// voidElements are the HTML elements without an end tag, which must not open a level that never closes.
var voidElements = map[string]bool{"area": true, "base": true, "br": true, "col": true, "embed": true, "hr": true, "img": true, "input": true, "link": true, "meta": true, "param": true, "source": true, "track": true, "wbr": true}

// openElement is one element the scanner is inside, and whether its content keeps its whitespace.
type openElement struct {
	name     string
	preserve bool
}

// compactMarkup removes the indentation between the tags of an XML or HTML document. Only whitespace that is the whole text between two tags and holds a line break changes. In XML it goes entirely, as the json transform removes it between JSON values. In HTML it becomes one line break, because a browser shows a line break between two inline elements as a space, and removing it would join their words. Text, attributes, comments and CDATA stay byte for byte, and so does everything inside pre, textarea, script and style and inside an element with xml:space="preserve". Output that is not one whole document, from its first start tag to the end tag that closes it, is returned unchanged, because a log line around markup may be what matters.
func compactMarkup(text string) string {
	start := strings.TrimLeft(text, " \t\r\n")
	if !strings.HasPrefix(start, "<") {
		return text
	}
	var builder strings.Builder
	builder.Grow(len(text))
	var stack []openElement
	root, closed, html := "", false, false
	preserved := func() bool { return len(stack) > 0 && stack[len(stack)-1].preserve }
	position := 0
	for position < len(text) {
		next := strings.IndexByte(text[position:], '<')
		if next < 0 {
			next = len(text) - position
		}
		between := text[position : position+next]
		position += next
		switch {
		case closed && strings.TrimSpace(between) != "":
			// Text after the root element means the output is not one document.
			return text
		case position < len(text) && !preserved() && strings.Trim(between, " \t\r\n") == "" && strings.Contains(between, "\n"):
			// The whitespace before the first tag keeps one line break, so the output starts where it did.
			if html || builder.Len() == 0 {
				builder.WriteByte('\n')
			}
		default:
			builder.WriteString(between)
		}
		if position >= len(text) {
			break
		}
		end, element, opening, selfClosing := markupToken(text, position)
		if end < 0 || closed && element != "" {
			return text
		}
		builder.WriteString(text[position:end])
		token := text[position:end]
		position = end
		if element == "" {
			continue
		}
		lower := strings.ToLower(element)
		if root == "" {
			if !opening {
				return text
			}
			root, html = element, lower == "html"
		}
		if !opening {
			// HTML may leave elements such as li and p unclosed, so an end tag closes everything opened after its element.
			index := len(stack) - 1
			for index >= 0 && !strings.EqualFold(stack[index].name, element) {
				index--
			}
			if index < 0 {
				// Browsers ignore an end tag without a matching start tag, and real pages have them; in XML it means the output is not a document.
				if html {
					continue
				}
				return text
			}
			stack = stack[:index]
			closed = len(stack) == 0
			continue
		}
		if selfClosing || html && voidElements[lower] {
			continue
		}
		preserve := preserved() || strings.Contains(token, `xml:space="preserve"`) || strings.Contains(token, "xml:space='preserve'") || html && keepsWhitespace[lower]
		stack = append(stack, openElement{name: element, preserve: preserve})
		if html && rawText[lower] {
			// The content of a script or style runs to its end tag, whatever it contains.
			closing := indexFold(text[position:], "</"+lower)
			if closing < 0 {
				return text
			}
			builder.WriteString(text[position : position+closing])
			position += closing
		}
	}
	if !closed {
		return text
	}
	return builder.String()
}

// markupToken reads the markup that starts at position: a comment, CDATA section, processing instruction, declaration or tag. It returns where the token ends and, for a tag, its element name, whether it opens the element and whether it closes itself. end is -1 when the token is not terminated or a < starts no markup.
func markupToken(text string, position int) (end int, element string, opening, selfClosing bool) {
	rest := text[position:]
	for _, delimiters := range [][2]string{{"<!--", "-->"}, {"<![CDATA[", "]]>"}, {"<?", "?>"}} {
		if strings.HasPrefix(rest, delimiters[0]) {
			closing := strings.Index(rest[len(delimiters[0]):], delimiters[1])
			if closing < 0 {
				return -1, "", false, false
			}
			return position + len(delimiters[0]) + closing + len(delimiters[1]), "", false, false
		}
	}
	if strings.HasPrefix(rest, "<!") {
		closing := strings.IndexByte(rest, '>')
		// A doctype with an internal subset ends at "]>", after the declarations it holds.
		if bracket := strings.IndexByte(rest, '['); bracket >= 0 && (closing < 0 || bracket < closing) {
			if closing = strings.Index(rest, "]>"); closing >= 0 {
				closing++
			}
		}
		if closing < 0 {
			return -1, "", false, false
		}
		return position + closing + 1, "", false, false
	}
	opening = true
	nameStart := 1
	if strings.HasPrefix(rest, "</") {
		opening, nameStart = false, 2
	}
	nameEnd := nameStart
	for nameEnd < len(rest) && isNameByte(rest[nameEnd], nameEnd == nameStart) {
		nameEnd++
	}
	if nameEnd == nameStart {
		return -1, "", false, false
	}
	// Quoted attribute values may contain >, so the tag ends at the first > outside quotes.
	quote := byte(0)
	for index := nameEnd; index < len(rest); index++ {
		character := rest[index]
		switch {
		case quote != 0:
			if character == quote {
				quote = 0
			}
		case character == '"' || character == '\'':
			quote = character
		case character == '>':
			return position + index + 1, rest[nameStart:nameEnd], opening, opening && rest[index-1] == '/'
		case character == '<':
			return -1, "", false, false
		}
	}
	return -1, "", false, false
}

// isNameByte reports whether a byte can be part of an element name; the first may not be a digit, a hyphen or a dot. Bytes of multibyte characters are accepted, as XML allows such names.
func isNameByte(character byte, first bool) bool {
	switch {
	case character >= 'a' && character <= 'z', character >= 'A' && character <= 'Z', character == '_', character == ':', character >= 0x80:
		return true
	case character >= '0' && character <= '9', character == '-', character == '.':
		return !first
	}
	return false
}

// indexFold finds substring in text ignoring ASCII case, as HTML end tags do, or returns -1.
func indexFold(text, substring string) int {
	for index := 0; index+len(substring) <= len(text); index++ {
		if strings.EqualFold(text[index:index+len(substring)], substring) {
			return index
		}
	}
	return -1
}
