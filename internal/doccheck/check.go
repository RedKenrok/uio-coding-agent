// Package doccheck validates local Markdown navigation in checkouts and release archives.
package doccheck

import (
	"fmt"
	"html"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

// document is the part of a Markdown file that link checking needs: the destinations it links to and the anchors other files may link to.
type document struct {
	links   []string
	anchors map[string]bool
}

// parse extracts every link destination and the GitHub-style heading anchors from one Markdown file. It uses a real Markdown parser so links inside code blocks are not mistaken for links.
func parse(source []byte) document {
	parsed := document{anchors: map[string]bool{}}
	counts := map[string]int{}
	tree := goldmark.New().Parser().Parse(text.NewReader(source))
	_ = ast.Walk(tree, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch typedNode := node.(type) {
		case *ast.Link:
			parsed.links = append(parsed.links, string(typedNode.Destination))
		case *ast.Image:
			parsed.links = append(parsed.links, string(typedNode.Destination))
		case *ast.Heading:
			slug := headingSlug(source, typedNode)
			candidate := slug
			// GitHub disambiguates collisions, including headings already ending in a suffix.
			for parsed.anchors[candidate] {
				counts[slug]++
				candidate = fmt.Sprintf("%s-%d", slug, counts[slug])
			}
			parsed.anchors[candidate] = true
		}
		return ast.WalkContinue, nil
	})
	return parsed
}

// headingSlug computes the GitHub-style fragment identifier for a Markdown heading node.
func headingSlug(source []byte, heading *ast.Heading) string {
	var label strings.Builder
	_ = ast.Walk(heading, func(child ast.Node, enter bool) (ast.WalkStatus, error) {
		if enter {
			if textNode, ok := child.(*ast.Text); ok {
				label.Write(textNode.Segment.Value(source))
			}
			if stringNode, ok := child.(*ast.String); ok {
				label.Write(stringNode.Value)
			}
		}
		return ast.WalkContinue, nil
	})
	return strings.Map(func(character rune) rune {
		if character == ' ' {
			return '-'
		}
		if character == '-' || character == '_' || unicode.IsLetter(character) || unicode.IsNumber(character) {
			return unicode.ToLower(character)
		}
		return -1
	}, html.UnescapeString(string(util.UnescapePunctuations([]byte(label.String())))))
}

// localTarget resolves a link destination relative to the file that contains it and returns the file path and the anchor. External links resolve to empty strings because only repository-local links are checked.
func localTarget(root, source, destination string) (string, string, error) {
	parsedURL, err := url.Parse(destination)
	if err != nil {
		return "", "", err
	}
	if parsedURL.IsAbs() || parsedURL.Host != "" {
		return "", "", nil
	}
	path := source
	if parsedURL.Path != "" {
		path = filepath.Join(filepath.Dir(source), filepath.FromSlash(parsedURL.Path))
	}
	if strings.HasPrefix(parsedURL.Path, "/") {
		path = filepath.Join(root, filepath.FromSlash(parsedURL.Path))
	}
	relativePath, err := filepath.Rel(root, path)
	if err != nil || relativePath == ".." || strings.HasPrefix(relativePath, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("link escapes documentation tree")
	}
	return path, parsedURL.Fragment, nil
}

// Check validates file targets and GitHub heading fragments without network access.
func Check(root string) error {
	root, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	documents := map[string]document{}
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			switch entry.Name() {
			case ".git", "dist", "bin", "temp":
				return filepath.SkipDir
			}
		} else if strings.EqualFold(filepath.Ext(path), ".md") {
			content, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			documents[path] = parse(content)
		}
		return nil
	})
	if err != nil {
		return err
	}
	var failures []string
	for source, parsed := range documents {
		for _, link := range parsed.links {
			target, fragment, err := localTarget(root, source, link)
			if err == nil && target == "" {
				continue
			}
			if err == nil {
				_, err = os.Stat(target)
				if err == nil && fragment != "" && strings.EqualFold(filepath.Ext(target), ".md") {
					if !documents[target].anchors[fragment] {
						err = fmt.Errorf("missing heading #%s", fragment)
					}
				}
			}
			if err != nil {
				relativePath, _ := filepath.Rel(root, source)
				failures = append(failures, fmt.Sprintf("%s: %s: %v", filepath.ToSlash(relativePath), link, err))
			}
		}
	}
	sort.Strings(failures)
	if len(failures) > 0 {
		return fmt.Errorf("broken documentation links:\n%s", strings.Join(failures, "\n"))
	}
	return nil
}

// Files follows local Markdown dependencies so an archive preserves linked evidence and assets.
func Files(root string, seeds []string) ([]string, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	pending := append([]string(nil), seeds...)
	seen := map[string]bool{}
	for len(pending) > 0 {
		relativePath := pending[0]
		pending = pending[1:]
		if seen[relativePath] {
			continue
		}
		seen[relativePath] = true
		if !strings.EqualFold(filepath.Ext(relativePath), ".md") {
			continue
		}
		source := filepath.Join(root, relativePath)
		content, err := os.ReadFile(source)
		if err != nil {
			return nil, err
		}
		for _, link := range parse(content).links {
			target, _, err := localTarget(root, source, link)
			if err != nil {
				return nil, fmt.Errorf("%s: %s: %w", relativePath, link, err)
			}
			if target == "" {
				continue
			}
			info, err := os.Stat(target)
			if err != nil {
				return nil, err
			}
			if !info.Mode().IsRegular() {
				return nil, fmt.Errorf("not a regular documentation input: %s", target)
			}
			dependency, err := filepath.Rel(root, target)
			if err != nil {
				return nil, err
			}
			pending = append(pending, dependency)
		}
	}
	files := make([]string, 0, len(seen))
	for path := range seen {
		files = append(files, path)
	}
	sort.Strings(files)
	return files, nil
}
