package output

import (
	"fmt"
	"html"
	"strings"

	"github.com/rivo/uniseg"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	east "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"

	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// decoded turns the escaped form Markdown stores for text (HTML entities and backslash-escaped punctuation) back into what the reader should see. Control sequences are removed afterwards, because an entity such as &#27; could otherwise smuggle one past the cleaning of the raw input.
func decoded(escaped string) string {
	return textutil.Clean(html.UnescapeString(string(util.UnescapePunctuations([]byte(escaped)))))
}

// span wraps content in one SGR attribute (such as "1" for bold). Italic ("3") and strikethrough ("9") are skipped on terminals that may not support them. The attribute is restored after any reset inside the content, so nested styles do not end the outer one early.
func (presentation *Presentation) span(content, attribute string) string {
	if !presentation.stdoutSupport.color || (attribute == "3" || attribute == "9") && !presentation.stdoutSupport.emphasis {
		return content
	}
	start := "\x1b[" + attribute + "m"
	return start + strings.ReplaceAll(content, "\x1b[0m", "\x1b[0m"+start) + "\x1b[0m"
}

// accent styles headings and links in bold blue, using a palette color that is readable on the theme's background when the terminal has 256 colors and the theme is not "terminal".
func (presentation *Presentation) accent(content string) string {
	attribute := "1;34"
	if presentation.stdoutSupport.extended && presentation.Theme != "terminal" {
		color := 25
		if presentation.Theme == "dark" {
			color = 75
		}
		attribute = fmt.Sprintf("1;38;5;%d", color)
	}
	return presentation.span(content, attribute)
}

// codeSpan styles inline code in cyan so it stands apart from bold text on every theme.
func (presentation *Presentation) codeSpan(content string) string {
	attribute := "36"
	if presentation.stdoutSupport.extended && presentation.Theme != "terminal" {
		color := 30
		if presentation.Theme == "dark" {
			color = 116
		}
		attribute = fmt.Sprintf("38;5;%d", color)
	}
	return presentation.span(content, attribute)
}

// inline renders the inline children of a Markdown node (text, emphasis, code, links) as one styled string without line wrapping. All text goes through cleaning, so model output cannot inject terminal control sequences.
func (presentation *Presentation) inline(node ast.Node, source []byte) string {
	var builder strings.Builder
	for child := node.FirstChild(); child != nil; child = child.NextSibling() {
		builder.WriteString(presentation.inline(child, source))
	}
	rendered := builder.String()
	switch typed := node.(type) {
	case *ast.Text:
		rendered = string(typed.Segment.Value(source))
		if !typed.IsRaw() {
			rendered = decoded(rendered)
		} else {
			rendered = textutil.Clean(rendered)
		}
		if typed.HardLineBreak() {
			rendered += "\n"
		} else if typed.SoftLineBreak() {
			rendered += " "
		}
	case *ast.String:
		rendered = decoded(string(typed.Value))
	case *ast.CodeSpan:
		rendered = presentation.codeSpan(strings.ReplaceAll(textutil.Clean(rendered), "\n", " "))
	case *ast.Emphasis:
		attribute := "3"
		if typed.Level == 2 {
			attribute = "1"
		}
		rendered = presentation.span(rendered, attribute)
	case *east.Strikethrough:
		rendered = presentation.span(rendered, "9")
	case *east.TaskCheckBox:
		rendered = "[ ] "
		if typed.IsChecked {
			rendered = "[x] "
		}
	case *ast.Link:
		destination := decoded(string(typed.Destination))
		// A link whose text is its address would show the address twice.
		if textutil.Clean(rendered) != destination {
			rendered += " (" + destination + ")"
		}
		rendered = presentation.accent(rendered)
	case *ast.Image:
		destination := decoded(string(typed.Destination))
		if textutil.Clean(rendered) != destination {
			rendered += " (" + destination + ")"
		}
	case *ast.AutoLink:
		rendered = presentation.accent(decoded(string(typed.URL(source))))
	case *ast.RawHTML:
		rendered = textutil.Clean(string(typed.Segments.Value(source)))
	}
	return rendered
}

// displayWidth is the number of terminal columns a string occupies. It is measured after cleaning, so control sequences count as zero.
func displayWidth(content string) int { return uniseg.StringWidth(textutil.Clean(content)) }

// wrap breaks content into lines of at most width columns. The prefix starts the first row of each source line and hanging starts every continuation row, which keeps list items and quotes aligned. Wrapping counts visible columns, so style attributes and code spacing stay intact, and a word wider than the line is split between grapheme clusters.
func wrap(content, prefix, hanging string, width int) string {
	var builder strings.Builder
	for lineIndex, line := range strings.Split(content, "\n") {
		if lineIndex > 0 {
			builder.WriteByte('\n')
		}
		builder.WriteString(prefix)
		used := displayWidth(prefix)
		for wordIndex, word := range strings.Split(line, " ") {
			wordWidth := displayWidth(word)
			if wordIndex > 0 {
				if used+1+wordWidth > width && used > displayWidth(prefix) {
					builder.WriteByte('\n')
					builder.WriteString(hanging)
					used = displayWidth(hanging)
				} else {
					builder.WriteByte(' ')
					used++
				}
			}
			state := -1
			for len(word) > 0 {
				if strings.HasPrefix(word, "\x1b[") {
					sequenceEnd := strings.IndexByte(word, 'm')
					if sequenceEnd >= 0 {
						builder.WriteString(word[:sequenceEnd+1])
						word = word[sequenceEnd+1:]
						continue
					}
				}
				cluster, rest, clusterWidth, next := uniseg.FirstGraphemeClusterInString(word, state)
				if used+clusterWidth > width && used > displayWidth(hanging) {
					builder.WriteByte('\n')
					builder.WriteString(hanging)
					used = displayWidth(hanging)
				}
				builder.WriteString(cluster)
				used += clusterWidth
				word, state = rest, next
			}
		}
	}
	return builder.String()
}

// renderMarkdown renders Markdown for a terminal width: headings and links are accented, code is indented, lists and quotes keep their indentation when wrapped, and tables that fit are aligned in columns. A table that does not fit is printed as one "header: value" line per cell, which stays readable on narrow terminals. The input is cleaned first, so no control sequence reaches the terminal.
func (presentation *Presentation) renderMarkdown(input string, width int) string {
	source := []byte(textutil.Clean(input))
	parser := goldmark.New(goldmark.WithExtensions(extension.Table, extension.Strikethrough, extension.TaskList))
	root := parser.Parser().Parse(text.NewReader(source))
	var builder strings.Builder
	var blocks func(ast.Node, string)
	blocks = func(node ast.Node, prefix string) {
		// Leave room for text on narrow terminals instead of letting nesting consume the line.
		prefix = bounded(prefix, max(0, width-2))
		switch typed := node.(type) {
		case *ast.Heading:
			// Keep the # markers so heading levels stay clear on every terminal, with or without color.
			marker := strings.Repeat("#", max(1, typed.Level)) + " "
			builder.WriteString(wrap(presentation.accent(marker+presentation.inline(node, source)), prefix, prefix, width) + "\n\n")
		case *ast.Paragraph, *ast.TextBlock:
			builder.WriteString(wrap(presentation.inline(node, source), prefix, prefix, width) + "\n")
			// A tight list item is a text block, which must not add the blank line that separates paragraphs.
			if _, ok := node.(*ast.Paragraph); ok {
				builder.WriteByte('\n')
			}
		case *ast.FencedCodeBlock, *ast.CodeBlock:
			if fence, ok := node.(*ast.FencedCodeBlock); ok && len(fence.Language(source)) > 0 {
				label := decoded(string(fence.Language(source)))
				color := presentation.foreground(Metadata, presentation.stdoutSupport)
				if color != "" {
					label = color + label + "\x1b[0m"
				}
				builder.WriteString(prefix + label + "\n")
			}
			// Start top-level code blocks at column 0 so copied Python, YAML and Makefiles keep their indentation.
			indent := prefix
			for i := 0; i < node.Lines().Len(); i++ {
				segment := node.Lines().At(i)
				builder.WriteString(indent + textutil.Clean(string(segment.Value(source))))
				if !strings.HasSuffix(string(segment.Value(source)), "\n") {
					builder.WriteByte('\n')
				}
			}
			builder.WriteByte('\n')
		case *ast.List:
			number := typed.Start
			for item := node.FirstChild(); item != nil; item = item.NextSibling() {
				marker := "- "
				if typed.IsOrdered() {
					marker = fmt.Sprintf("%d. ", number)
					number++
				}
				itemPrefix := bounded(prefix, max(0, width-len(marker)-1))
				first := item.FirstChild()
				if first != nil && (first.Kind() == ast.KindTextBlock || first.Kind() == ast.KindParagraph) {
					builder.WriteString(wrap(presentation.inline(first, source), itemPrefix+marker, itemPrefix+strings.Repeat(" ", len(marker)), width) + "\n")
					first = first.NextSibling()
				}
				for child := first; child != nil; child = child.NextSibling() {
					blocks(child, itemPrefix+strings.Repeat(" ", len(marker)))
				}
			}
			builder.WriteByte('\n')
		case *ast.Blockquote:
			for child := node.FirstChild(); child != nil; child = child.NextSibling() {
				blocks(child, prefix+"> ")
			}
		case *ast.ThematicBreak:
			builder.WriteString(prefix + strings.Repeat("-", min(20, max(1, width-displayWidth(prefix)))) + "\n\n")
		case *east.Table:
			var rows [][]string
			var columnWidths []int
			for row := node.FirstChild(); row != nil; row = row.NextSibling() {
				var cells []string
				for cell := row.FirstChild(); cell != nil; cell = cell.NextSibling() {
					rendered := presentation.inline(cell, source)
					column := len(cells)
					if column == len(columnWidths) {
						columnWidths = append(columnWidths, 0)
					}
					columnWidths[column] = max(columnWidths[column], displayWidth(rendered))
					cells = append(cells, rendered)
				}
				rows = append(rows, cells)
			}
			total := displayWidth(prefix) + 3*(len(columnWidths)-1)
			for _, columnWidth := range columnWidths {
				total += columnWidth
			}
			for rowIndex, row := range rows {
				if total <= width {
					builder.WriteString(prefix)
					for column, cell := range row {
						if column > 0 {
							builder.WriteString(" | ")
						}
						builder.WriteString(cell + strings.Repeat(" ", columnWidths[column]-displayWidth(cell)))
					}
					builder.WriteByte('\n')
				} else if rowIndex > 0 || len(rows) == 1 {
					for column, cell := range row {
						label := textutil.Clean(rows[0][column]) + ": "
						builder.WriteString(wrap(label+cell, prefix, prefix+"  ", width) + "\n")
					}
					builder.WriteByte('\n')
				}
			}
			builder.WriteByte('\n')
		case *ast.HTMLBlock:
			literal := string(typed.Lines().Value(source))
			if typed.HasClosure() {
				literal += string(typed.ClosureLine.Value(source))
			}
			builder.WriteString(wrap(textutil.Clean(literal), prefix, prefix, width) + "\n\n")
		default:
			for child := node.FirstChild(); child != nil; child = child.NextSibling() {
				blocks(child, prefix)
			}
		}
	}
	blocks(root, "")
	// The input's own trailing newlines are kept, so callers that append their own spacing see the same count they passed in.
	return strings.TrimRight(builder.String(), "\n") + strings.Repeat("\n", max(1, len(input)-len(strings.TrimRight(input, "\n"))))
}
