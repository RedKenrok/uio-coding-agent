package doccheck

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	markdown "github.com/yuin/goldmark/ast"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/text"

	"github.com/RedKenrok/uio-coding-agent/internal/buildinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/cli"
	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/models"
)

// historicalDocuments are skipped by the identifier and path checks because they record measurements of the code as it was when they were taken, so a later rename does not make them wrong.
var historicalDocuments = map[string]bool{
	"docs/technical/performance/findings.md": true,
}

// prospectiveDocument reports a page that describes work that does not exist yet, so the names they use are expected to be missing from the code.
func prospectiveDocument(path string) bool {
	return strings.HasPrefix(path, "docs/plans/") || path == "docs/feature_request.md"
}

// codeSpan is one inline code span of a document with the line it starts on, so a failure points at the place to fix.
type codeSpan struct {
	path string
	line int
	text string
}

// TestDocumentationMatchesCode fails when the documentation names a version, Go identifier, repository path, setting key, command or flag that the code does not have. Links are checked by TestRepositoryLinks; this test covers the names inside code spans, which a link checker cannot see.
func TestDocumentationMatchesCode(t *testing.T) {
	root := filepath.Join("..", "..")
	spans, prose := documentationSpans(t, root)
	index := packageIndex(t, root)
	goFiles := goFileNames(t, root)
	settings := settingPatterns()
	commands := commandNames(t, root)
	var failures []string
	for _, span := range spans {
		problem := checkIdentifier(index, span)
		if problem == "" {
			problem = checkUnqualified(index, goFiles, span.text)
		}
		if problem == "" {
			problem = checkPath(root, span)
		}
		if problem == "" {
			problem = checkSetting(settings, span.text)
		}
		if problem == "" {
			problem = checkCommand(commands, span.text)
		}
		if problem != "" {
			failures = append(failures, fmt.Sprintf("%s:%d: %s", span.path, span.line, problem))
		}
	}
	failures = append(failures, checkVersions(prose)...)
	failures = append(failures, checkDuplicateHeadings(prose)...)
	failures = append(failures, checkSettingsExamples(t, prose)...)
	sort.Strings(failures)
	if len(failures) > 0 {
		t.Fatalf("documentation differs from the code:\n%s", strings.Join(failures, "\n"))
	}
}

// documentationSpans reads every current Markdown page: the docs tree and the README files outside it. It returns the code spans of the pages that describe the code as it is, and the full text of each page for the version check.
func documentationSpans(t *testing.T, root string) ([]codeSpan, map[string]string) {
	t.Helper()
	var spans []codeSpan
	prose := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relative, _ := filepath.Rel(root, path)
		relative = filepath.ToSlash(relative)
		if entry.IsDir() {
			switch entry.Name() {
			case ".git", "dist", "bin", "temp", "testdata", "node_modules":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.EqualFold(filepath.Ext(path), ".md") || prospectiveDocument(relative) {
			return nil
		}
		if !strings.HasPrefix(relative, "docs/") && !strings.EqualFold(entry.Name(), "README.md") {
			return nil
		}
		source, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		prose[relative] = string(source)
		if historicalDocuments[relative] {
			return nil
		}
		tree := goldmark.New().Parser().Parse(text.NewReader(source))
		return markdown.Walk(tree, func(node markdown.Node, entering bool) (markdown.WalkStatus, error) {
			if !entering || node.Kind() != markdown.KindCodeSpan {
				return markdown.WalkContinue, nil
			}
			var content strings.Builder
			start := -1
			for child := node.FirstChild(); child != nil; child = child.NextSibling() {
				if textNode, ok := child.(*markdown.Text); ok {
					if start < 0 {
						start = textNode.Segment.Start
					}
					content.Write(textNode.Segment.Value(source))
				}
			}
			line := 1 + strings.Count(string(source[:max(start, 0)]), "\n")
			spans = append(spans, codeSpan{path: relative, line: line, text: content.String()})
			return markdown.WalkSkipChildren, nil
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	return spans, prose
}

// goPackage holds the names one package declares at the top level and the members (methods, fields and interface methods) of each type, which is what a documentation reference such as core.Loop.Run needs.
type goPackage struct {
	names   map[string]bool
	members map[string]map[string]bool
	// embedded lists the types each type embeds, so a member promoted from an embedded type still counts.
	embedded map[string][]string
}

// packageIndex parses every Go file of the module and groups the declarations by package name. Documentation names packages by their short name, so packages that share a name are merged; a reference is accepted when any of them declares it.
func packageIndex(t *testing.T, root string) map[string]*goPackage {
	t.Helper()
	index := map[string]*goPackage{}
	fileSet := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			switch entry.Name() {
			case ".git", "dist", "bin", "temp", "testdata", "node_modules", "docs":
				return filepath.SkipDir
			}
			return nil
		}
		if filepath.Ext(path) != ".go" {
			return nil
		}
		parsed, err := parser.ParseFile(fileSet, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		name := strings.TrimSuffix(parsed.Name.Name, "_test")
		if name == "main" {
			return nil
		}
		declared := index[name]
		if declared == nil {
			declared = &goPackage{names: map[string]bool{}, members: map[string]map[string]bool{}, embedded: map[string][]string{}}
			index[name] = declared
		}
		declared.add(parsed)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return index
}

// add records the top-level declarations of one file.
func (declared *goPackage) add(parsed *ast.File) {
	member := func(typeName, name string) {
		if declared.members[typeName] == nil {
			declared.members[typeName] = map[string]bool{}
		}
		declared.members[typeName][name] = true
	}
	for _, declaration := range parsed.Decls {
		switch typed := declaration.(type) {
		case *ast.FuncDecl:
			if typed.Recv == nil {
				declared.names[typed.Name.Name] = true
				continue
			}
			member(receiverName(typed.Recv.List[0].Type), typed.Name.Name)
		case *ast.GenDecl:
			for _, specification := range typed.Specs {
				switch spec := specification.(type) {
				case *ast.ValueSpec:
					for _, name := range spec.Names {
						declared.names[name.Name] = true
					}
				case *ast.TypeSpec:
					declared.names[spec.Name.Name] = true
					var fields []*ast.Field
					switch body := spec.Type.(type) {
					case *ast.StructType:
						fields = body.Fields.List
					case *ast.InterfaceType:
						fields = body.Methods.List
					}
					for _, field := range fields {
						for _, name := range field.Names {
							member(spec.Name.Name, name.Name)
						}
						if len(field.Names) == 0 {
							embedded := receiverName(field.Type)
							member(spec.Name.Name, embedded)
							declared.embedded[spec.Name.Name] = append(declared.embedded[spec.Name.Name], embedded)
						}
					}
				}
			}
		}
	}
}

// receiverName strips pointers, package qualifiers and type parameters from a type expression, leaving the bare type name.
func receiverName(expression ast.Expr) string {
	switch typed := expression.(type) {
	case *ast.StarExpr:
		return receiverName(typed.X)
	case *ast.SelectorExpr:
		return typed.Sel.Name
	case *ast.IndexExpr:
		return receiverName(typed.X)
	case *ast.IndexListExpr:
		return receiverName(typed.X)
	case *ast.Ident:
		return typed.Name
	}
	return ""
}

// hasMember reports whether a type, or a type it embeds, has the member. Embedded types from other packages are looked up by name in every package.
func hasMember(index map[string]*goPackage, declared *goPackage, typeName, name string, seen map[string]bool) bool {
	if seen[typeName] {
		return false
	}
	seen[typeName] = true
	if declared.members[typeName][name] {
		return true
	}
	for _, embedded := range declared.embedded[typeName] {
		for _, candidate := range index {
			if candidate.names[embedded] && hasMember(index, candidate, embedded, name, seen) {
				return true
			}
		}
	}
	return false
}

// identifierPattern matches a package-qualified Go name such as core.Loop.Run, projection.For(protocol) or core.Segment*. The exported second part keeps setting keys such as output.theme out.
var identifierPattern = regexp.MustCompile(`^([a-z][a-z0-9]*)\.([A-Z]\w*)((?:\.\w+)*)(\*|\(.*\))?$`)

// checkIdentifier reports a package-qualified name that its package does not declare. Names of packages outside the module, such as json.RawMessage, are not checked.
func checkIdentifier(index map[string]*goPackage, span codeSpan) string {
	match := identifierPattern.FindStringSubmatch(span.text)
	if match == nil {
		return ""
	}
	declared := index[match[1]]
	if declared == nil {
		return ""
	}
	name := match[2]
	if match[4] == "*" && match[3] == "" {
		for candidate := range declared.names {
			if strings.HasPrefix(candidate, name) {
				return ""
			}
		}
		return fmt.Sprintf("no name starting with %s.%s", match[1], name)
	}
	// The documentation writes a method of a package's main type, such as store.Store.Usage, as store.Usage.
	mainType := strings.ToUpper(match[1][:1]) + match[1][1:]
	mainTypeMethod := match[3] == "" && declared.members[mainType][name]
	if !declared.names[name] && !mainTypeMethod {
		return fmt.Sprintf("package %s declares no %s", match[1], name)
	}
	owner := name
	for _, part := range strings.Split(strings.TrimPrefix(match[3], "."), ".") {
		if part == "" {
			continue
		}
		if !hasMember(index, declared, owner, part, map[string]bool{}) {
			return fmt.Sprintf("%s.%s has no member %s", match[1], owner, part)
		}
		owner = part
	}
	return ""
}

// pathPrefixes are the top-level directories whose paths the documentation names; a code span starting with one of them must name a file or directory that exists.
var pathPrefixes = []string{"internal/", "e2e/", "tools/", "cmd/", "completions/", "testdata/"}

// checkPath reports a repository path that does not exist. Only the first word counts, so a command line such as "tools/bench --compare" checks the tool itself.
func checkPath(root string, span codeSpan) string {
	fields := strings.Fields(span.text)
	if len(fields) == 0 {
		return ""
	}
	path := fields[0]
	matched := false
	for _, prefix := range pathPrefixes {
		matched = matched || strings.HasPrefix(path, prefix)
	}
	if !matched {
		return ""
	}
	if strings.ContainsAny(path, "*?[") {
		found, _ := filepath.Glob(filepath.Join(root, path))
		if len(found) == 0 {
			return "no file matches " + path
		}
		return ""
	}
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(path))); err != nil {
		return "missing path " + path
	}
	return ""
}

// settingPatterns lists every setting key the registry knows for the default configuration, split into segments. The provider or model name in a providers or models key is replaced by a wildcard, because the documentation uses its own example names.
func settingPatterns() [][]string {
	catalog, err := models.Load(config.Loaded{Settings: config.Defaults()})
	if err != nil {
		panic(err)
	}
	var patterns [][]string
	for _, entry := range models.Registry(catalog) {
		patterns = append(patterns, settingSegments(entry.Key))
	}
	// The documentation names the old keys that settings files may still hold.
	for _, key := range config.RenamedKeys() {
		patterns = append(patterns, settingSegments(key))
	}
	return patterns
}

// settingSegments splits a key at dots outside quotes, so a quoted model ID such as "local/model:1.5" stays one segment, and replaces a provider or model name with a wildcard.
func settingSegments(key string) []string {
	var segments []string
	var current strings.Builder
	quoted := false
	for _, character := range key {
		switch {
		case character == '"':
			quoted = !quoted
			current.WriteRune(character)
		case character == '.' && !quoted:
			segments = append(segments, current.String())
			current.Reset()
		default:
			current.WriteRune(character)
		}
	}
	segments = append(segments, current.String())
	if len(segments) > 1 && (segments[0] == "providers" || segments[0] == "models") {
		segments[1] = "*"
	}
	return segments
}

// settingPattern matches a code span that names a setting, optionally with a value, such as limits.max_skills = 0 or providers.NAME.chat.cache_key. Upper-case segments and * are placeholders.
var settingPattern = regexp.MustCompile(`^(cache|limits|output|retention|subagents|tools|providers|models)((?:\.(?:[a-z_]+|[A-Z]+|\*|"[^"]*"))+)(?: = .*)?$`)

// checkSetting reports a setting key that the registry does not list.
func checkSetting(patterns [][]string, span string) string {
	match := settingPattern.FindStringSubmatch(span)
	if match == nil {
		return ""
	}
	key := strings.Fields(span)[0]
	// A file name such as retention.go has the shape of a key.
	if slices.Contains([]string{".go", ".md", ".sql", ".sh", ".json", ".toml"}, filepath.Ext(key)) {
		return ""
	}
	wanted := settingSegments(key)
	placeholder := func(segment string) bool {
		return segment == "*" || (segment == strings.ToUpper(segment) && !strings.ContainsAny(segment, "\"_"))
	}
	for _, pattern := range patterns {
		if matchSegments(wanted, pattern, placeholder) {
			return ""
		}
	}
	return "unknown setting " + key
}

// matchSegments compares a documented key with a registry key. A placeholder matches one segment, and a trailing * also matches the rest of the key.
func matchSegments(wanted, pattern []string, placeholder func(string) bool) bool {
	for position, segment := range wanted {
		if position == len(wanted)-1 && segment == "*" && len(pattern) > position {
			return true
		}
		if position >= len(pattern) {
			return false
		}
		if segment != pattern[position] && !placeholder(segment) && pattern[position] != "*" {
			return false
		}
	}
	return len(wanted) == len(pattern)
}

// commandNames reads the command and alias names from the generated command list in the commands reference. internal/app keeps that list equal to its command table, so this test does not need the unexported table.
func commandNames(t *testing.T, root string) map[string]bool {
	t.Helper()
	source, err := os.ReadFile(filepath.Join(root, "docs", "reference", "commands.md"))
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	section := strings.SplitN(strings.SplitN(string(source), "## Command list\n", 2)[1], "\n#", 2)[0]
	for _, match := range regexp.MustCompile("`uio ([a-z][a-z_-]*)|Alias: `([a-z_]+)`").FindAllStringSubmatch(section, -1) {
		names[match[1]+match[2]] = true
	}
	if len(names) == 0 {
		t.Fatal("the commands reference has no command list")
	}
	// agent is intentionally hidden from the human command list and completions, but documented for primary agents.
	names["agent"] = true
	return names
}

// promptExamples are code spans that look like a command but show a prompt that uio refuses, which is the point of the example.
var promptExamples = map[string]bool{
	"uio clear the cache": true,
}

// checkCommand reports a uio command line whose command word or flags uio does not have. Quoted words, "--" and upper-case placeholders start a prompt or stand for a value, so they are not checked. apply_patch reads its own arguments, so its flags are not uio's.
func checkCommand(commands map[string]bool, span string) string {
	fields := strings.Fields(span)
	if len(fields) < 2 || fields[0] != "uio" || promptExamples[span] {
		return ""
	}
	flags := map[string]bool{}
	for _, flag := range cli.Flags {
		for _, name := range flag.Names {
			flags[name] = true
		}
	}
	word := fields[1]
	if !strings.HasPrefix(word, "-") && !strings.HasPrefix(word, "\"") && word != strings.ToUpper(word) && !commands[word] {
		return "unknown command uio " + word
	}
	if word == "apply_patch" || word == "applypatch" {
		return ""
	}
	for _, field := range fields[1:] {
		flag := strings.Trim(field, "[]()")
		if flag == "--" || strings.HasPrefix(field, "\"") {
			break
		}
		if strings.HasPrefix(flag, "--") {
			flag, _, _ = strings.Cut(flag, "=")
		}
		// A lone "-" is an argument, as in "uio continue -", not a flag.
		if strings.HasPrefix(flag, "-") && flag != "-" && !flags[flag] {
			return "unknown flag " + flag
		}
	}
	return ""
}

// versionPatterns find each version the documentation states; the number must equal the constant in internal/buildinfo that the binary reports with --version --verbose.
var versionPatterns = []struct {
	pattern *regexp.Regexp
	current int
}{
	{regexp.MustCompile(`(?i)database schema[^.]{0,40}?version (\d+)`), buildinfo.Schema},
	{regexp.MustCompile(`(?i)tool schema[^.]{0,40}?version (\d+)`), buildinfo.ToolSchema},
	{regexp.MustCompile(`(?i)renderer[^.]{0,40}?version (\d+)`), buildinfo.Renderer},
}

// checkVersions reports every stated schema, tool schema or renderer version that differs from the code.
func checkVersions(prose map[string]string) []string {
	var failures []string
	for path, content := range prose {
		for _, version := range versionPatterns {
			for _, match := range version.pattern.FindAllStringSubmatchIndex(content, -1) {
				stated, _ := strconv.Atoi(content[match[2]:match[3]])
				if stated != version.current {
					line := 1 + strings.Count(content[:match[0]], "\n")
					failures = append(failures, fmt.Sprintf("%s:%d: %q states version %d, the code has %d", path, line, content[match[0]:match[1]], stated, version.current))
				}
			}
		}
	}
	return failures
}

// TestDriftChecksRejectDrift feeds each check a name the code does not have, so a check that silently accepts everything fails here rather than letting the documentation drift.
func TestDriftChecksRejectDrift(t *testing.T) {
	root := filepath.Join("..", "..")
	index := packageIndex(t, root)
	settings := settingPatterns()
	commands := commandNames(t, root)
	for _, valid := range []string{"core.Loop.Run", "store.Usage", "models.Catalog.ReplayFingerprint", "projection.For(protocol)", "core.Segment*", "json.RawMessage"} {
		if problem := checkIdentifier(index, codeSpan{text: valid}); problem != "" {
			t.Errorf("rejected %s: %s", valid, problem)
		}
	}
	for _, invalid := range []string{"core.Missing", "core.Loop.Missing", "store.Missing", "core.Absent*"} {
		if checkIdentifier(index, codeSpan{text: invalid}) == "" {
			t.Errorf("accepted %s", invalid)
		}
	}
	if checkPath(root, codeSpan{text: "internal/doccheck/check.go"}) != "" || checkPath(root, codeSpan{text: "internal/missing.go --flag"}) == "" {
		t.Error("path check")
	}
	goFiles := goFileNames(t, root)
	for _, valid := range []string{"check.go", "Footer.Line", "localTarget", "AGENTS.md", "maxItems"} {
		if problem := checkUnqualified(index, goFiles, valid); problem != "" {
			t.Errorf("rejected %s: %s", valid, problem)
		}
	}
	for _, invalid := range []string{"missing.go", "Footer.Missing", "missingName()"} {
		if checkUnqualified(index, goFiles, invalid) == "" {
			t.Errorf("accepted %s", invalid)
		}
	}
	for _, valid := range []string{"limits.max_steps = 10", "providers.NAME.chat.cache_key", "models.\"local/model:1.5\".context_window", "providers.*", "retention.go"} {
		if problem := checkSetting(settings, valid); problem != "" {
			t.Errorf("rejected %s: %s", valid, problem)
		}
	}
	for _, invalid := range []string{"limits.missing", "providers.NAME.missing"} {
		if checkSetting(settings, invalid) == "" {
			t.Errorf("accepted %s", invalid)
		}
	}
	for _, valid := range []string{"uio status --json", "uio list", "uio continue -", "uio \"PROMPT\"", "uio -- help", "uio WORD"} {
		if problem := checkCommand(commands, valid); problem != "" {
			t.Errorf("rejected %s: %s", valid, problem)
		}
	}
	for _, invalid := range []string{"uio missing", "uio status --missing"} {
		if checkCommand(commands, invalid) == "" {
			t.Errorf("accepted %s", invalid)
		}
	}
	stale := map[string]string{"page.md": fmt.Sprintf("The database schema is version %d. The tool schema version %d. The renderer remains version %d.", buildinfo.Schema+1, buildinfo.ToolSchema+1, buildinfo.Renderer+1)}
	if failures := checkVersions(stale); len(failures) != 3 {
		t.Errorf("version check: %v", failures)
	}
	duplicate := map[string]string{"page.md": "# Title\n\n## Retry\n\n### `retry`\n"}
	if failures := checkDuplicateHeadings(duplicate); len(failures) != 1 {
		t.Errorf("duplicate heading check: %v", failures)
	}
	badSettings := map[string]string{
		"page.md": "```sh\nuio settings set output.verbosity compact\nuio settings set output.theme neon\nuio settings set limits.max_steps nope\n```\n",
	}
	if failures := checkSettingsExamples(t, badSettings); len(failures) != 3 {
		t.Errorf("settings example check: %v", failures)
	}
	goodSettings := map[string]string{
		"page.md": "```sh\nuio settings set output.verbosity quiet\nuio settings set --scope project limits.max_steps 20\nuio settings set providers.local.protocol openai-chat providers.local.base_url http://localhost:11434/v1 providers.local.api_key_env ''\n```\n",
	}
	if failures := checkSettingsExamples(t, goodSettings); len(failures) != 0 {
		t.Errorf("settings example check rejected valid commands: %v", failures)
	}
}

// checkDuplicateHeadings reports any page that defines two headings with the same base GitHub fragment slug, because links targeting that slug silently land on the first heading.
func checkDuplicateHeadings(prose map[string]string) []string {
	var failures []string
	for path, content := range prose {
		if historicalDocuments[path] {
			continue
		}
		source := []byte(content)
		tree := goldmark.New().Parser().Parse(text.NewReader(source))
		seen := map[string]int{}
		_ = markdown.Walk(tree, func(node markdown.Node, entering bool) (markdown.WalkStatus, error) {
			if !entering {
				return markdown.WalkContinue, nil
			}
			heading, ok := node.(*markdown.Heading)
			if !ok {
				return markdown.WalkContinue, nil
			}
			slug := headingSlug(source, heading)
			if slug == "" {
				return markdown.WalkContinue, nil
			}
			line := 1
			if heading.Lines().Len() > 0 {
				line = 1 + strings.Count(content[:heading.Lines().At(0).Start], "\n")
			}
			if first, exists := seen[slug]; exists {
				failures = append(failures, fmt.Sprintf("%s:%d: duplicate heading slug #%s (first at line %d)", path, line, slug, first))
			} else {
				seen[slug] = line
			}
			return markdown.WalkContinue, nil
		})
	}
	return failures
}

// checkSettingsExamples validates every concrete "uio settings set ..." example in inline code spans and fenced code blocks against the real config encoder and validator.
func checkSettingsExamples(t *testing.T, prose map[string]string) []string {
	t.Helper()
	var failures []string
	for path, content := range prose {
		if historicalDocuments[path] {
			continue
		}
		source := []byte(content)
		tree := goldmark.New().Parser().Parse(text.NewReader(source))
		_ = markdown.Walk(tree, func(node markdown.Node, entering bool) (markdown.WalkStatus, error) {
			if !entering {
				return markdown.WalkContinue, nil
			}
			switch typed := node.(type) {
			case *markdown.CodeSpan:
				var textBuilder strings.Builder
				start := -1
				for child := typed.FirstChild(); child != nil; child = child.NextSibling() {
					if textNode, ok := child.(*markdown.Text); ok {
						if start < 0 {
							start = textNode.Segment.Start
						}
						textBuilder.Write(textNode.Segment.Value(source))
					}
				}
				line := 1 + strings.Count(content[:max(start, 0)], "\n")
				if problem := validateSettingsSetCommand(t, textBuilder.String()); problem != "" {
					failures = append(failures, fmt.Sprintf("%s:%d: %s", path, line, problem))
				}
				return markdown.WalkSkipChildren, nil
			case *markdown.FencedCodeBlock:
				lines := typed.Lines()
				var blockLines []string
				baseLine := 1
				if lines.Len() > 0 {
					baseLine = 1 + strings.Count(content[:lines.At(0).Start], "\n")
				}
				for index := 0; index < lines.Len(); index++ {
					segment := lines.At(index)
					blockLines = append(blockLines, strings.TrimRight(string(segment.Value(source)), "\r\n"))
				}
				for _, command := range extractShellCommands(blockLines, baseLine) {
					if problem := validateSettingsSetCommand(t, command.text); problem != "" {
						failures = append(failures, fmt.Sprintf("%s:%d: %s", path, command.line, problem))
					}
				}
				return markdown.WalkSkipChildren, nil
			}
			return markdown.WalkContinue, nil
		})
	}
	return failures
}

// shellCommand holds one logical command joined across backslash continuations together with its starting line number.
type shellCommand struct {
	line int
	text string
}

// extractShellCommands joins backslash-continued lines in a fenced code block into logical command lines.
func extractShellCommands(lines []string, baseLine int) []shellCommand {
	var commands []shellCommand
	var current strings.Builder
	startLine := 0
	for index, line := range lines {
		trimmed := strings.TrimSpace(line)
		if current.Len() == 0 {
			if trimmed == "" || strings.HasPrefix(trimmed, "#") {
				continue
			}
			startLine = baseLine + index
		} else {
			current.WriteByte(' ')
		}
		if strings.HasSuffix(trimmed, "\\") {
			current.WriteString(strings.TrimSpace(strings.TrimSuffix(trimmed, "\\")))
			continue
		}
		current.WriteString(trimmed)
		commands = append(commands, shellCommand{line: startLine, text: current.String()})
		current.Reset()
	}
	if current.Len() > 0 {
		commands = append(commands, shellCommand{line: startLine, text: current.String()})
	}
	return commands
}

// splitShellWords splits a simple shell command line into arguments, respecting single and double quotes and stopping at an unquoted # comment.
func splitShellWords(input string) ([]string, bool) {
	var words []string
	var current strings.Builder
	inSingle := false
	inDouble := false
	hasToken := false
	for index := 0; index < len(input); index++ {
		ch := input[index]
		switch {
		case inSingle:
			if ch == '\'' {
				inSingle = false
			} else {
				current.WriteByte(ch)
			}
		case inDouble:
			if ch == '"' {
				inDouble = false
			} else if ch == '\\' && index+1 < len(input) {
				index++
				current.WriteByte(input[index])
			} else {
				current.WriteByte(ch)
			}
		case ch == '\'':
			inSingle = true
			hasToken = true
		case ch == '"':
			inDouble = true
			hasToken = true
		case ch == '#':
			if !hasToken {
				return words, true
			}
			current.WriteByte(ch)
		case ch == ' ' || ch == '\t':
			if hasToken {
				words = append(words, current.String())
				current.Reset()
				hasToken = false
			}
		default:
			current.WriteByte(ch)
			hasToken = true
		}
	}
	if inSingle || inDouble {
		return nil, false
	}
	if hasToken {
		words = append(words, current.String())
	}
	return words, true
}

// validateSettingsSetCommand parses a "uio settings set ..." command and checks its keys and values with config.EncodeValues and config.EditMany. Synopsis lines with syntax placeholders such as KEY, VALUE or [...] are skipped.
func validateSettingsSetCommand(t *testing.T, command string) string {
	t.Helper()
	words, ok := splitShellWords(command)
	if !ok || len(words) < 4 || words[0] != "uio" || words[1] != "settings" || words[2] != "set" {
		return ""
	}
	scope := "user"
	var positional []string
	for index := 3; index < len(words); index++ {
		word := words[index]
		if strings.HasPrefix(word, "[") || strings.Contains(word, "|") || word == "..." {
			return ""
		}
		if word == "--json" {
			continue
		}
		if word == "--scope" && index+1 < len(words) {
			scope = words[index+1]
			index++
			continue
		}
		if strings.HasPrefix(word, "--scope=") {
			scope = strings.TrimPrefix(word, "--scope=")
			continue
		}
		if strings.HasPrefix(word, "-") {
			return ""
		}
		positional = append(positional, word)
	}
	if len(positional) == 0 || len(positional)%2 != 0 {
		return ""
	}
	order := []string{}
	grouped := map[string][]string{}
	for index := 0; index < len(positional); index += 2 {
		key, value := positional[index], positional[index+1]
		if key == strings.ToUpper(key) || value == "..." || (value != "" && value == strings.ToUpper(value) && !strings.ContainsAny(value, "_/.:0123456789")) {
			return ""
		}
		if _, seen := grouped[key]; !seen {
			order = append(order, key)
		}
		grouped[key] = append(grouped[key], value)
	}
	changes := make([]config.Change, 0, len(order))
	for _, key := range order {
		literal, err := config.EncodeValues(key, grouped[key])
		if err != nil {
			return fmt.Sprintf("invalid settings example %q: %v", command, err)
		}
		encoded := literal
		changes = append(changes, config.Change{Key: key, Literal: &encoded})
	}
	directory := t.TempDir()
	userPath := filepath.Join(directory, "user.toml")
	projectPath := filepath.Join(directory, "project.toml")
	// Examples on custom-endpoint pages may set a model field for a custom provider defined earlier on the page; seed that provider so the model leaf and its value are still validated in full.
	var seedProviders strings.Builder
	seeded := map[string]bool{}
	for _, key := range order {
		parts, err := config.ParseKey(key)
		if err != nil || len(parts) < 3 || parts[0] != "models" {
			continue
		}
		provider, _, ok := strings.Cut(parts[1], "/")
		if !ok || seeded[provider] {
			continue
		}
		if _, builtIn := config.Defaults().Providers[provider]; builtIn {
			continue
		}
		seeded[provider] = true
		fmt.Fprintf(&seedProviders, "[providers.%q]\nprotocol = \"openai-chat\"\nbase_url = \"http://127.0.0.1:8080/v1\"\napi_key_env = \"\"\n", provider)
	}
	if seedProviders.Len() > 0 {
		if err := os.WriteFile(userPath, []byte(seedProviders.String()), 0600); err != nil {
			t.Fatal(err)
		}
	}
	target := userPath
	loadedProject := ""
	if scope == "project" {
		target = projectPath
		loadedProject = projectPath
	}
	loaded, err := config.LoadPaths(userPath, "")
	if err != nil {
		t.Fatal(err)
	}
	validator := loaded.EditValidator(target, loadedProject, func(candidate config.Loaded) error {
		catalog, err := models.Load(candidate)
		if err != nil {
			return err
		}
		if _, err := catalog.Plan(catalog.Model, catalog.Effort); err != nil {
			return err
		}
		return nil
	})
	if _, err := config.EditMany(target, "", changes, validator); err != nil {
		return fmt.Sprintf("invalid settings example %q: %v", command, err)
	}
	return ""
}

// goFileNames lists the base names of the module's Go files, so a page can name a file such as plan.go next to the identifier it describes.
func goFileNames(t *testing.T, root string) map[string]bool {
	t.Helper()
	names := map[string]bool{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() && (entry.Name() == ".git" || entry.Name() == "docs") {
			return filepath.SkipDir
		}
		if filepath.Ext(path) == ".go" {
			names[entry.Name()] = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return names
}

// memberPattern matches a type and member without a package, such as Footer.Line; the lower-case second letter leaves out file names such as AGENTS.md. camelPattern matches an unexported Go name such as makePlan; snake_case JSON fields and plain words do not match.
var (
	memberPattern = regexp.MustCompile(`^([A-Z][a-z][A-Za-z0-9]*)\.([A-Za-z]\w*)(\(\))?$`)
	camelPattern  = regexp.MustCompile(`^[a-z]+[A-Z][A-Za-z0-9]*(\(\))?$`)
	goFilePattern = regexp.MustCompile(`^[a-z0-9_]+\.go$`)
)

// schemaKeywords are JSON Schema words and fields of Google's Gemini API that look like unexported Go names.
var schemaKeywords = map[string]bool{
	"maxItems": true, "minItems": true, "additionalProperties": true, "anyOf": true,
	"inputTokenLimit": true, "outputTokenLimit": true, "supportedGenerationMethods": true, "nextPageToken": true,
	"generateContent": true, "streamGenerateContent": true, "inlineData": true, "thoughtSignature": true,
	"functionCall": true, "functionResponse": true, "responseJsonSchema": true, "parametersJsonSchema": true,
	"thinkingLevel": true, "thinkingBudget": true, "includeThoughts": true, "systemInstruction": true,
	"usageMetadata": true, "promptTokenCount": true, "candidatesTokenCount": true, "thoughtsTokenCount": true, "cachedContentTokenCount": true, "responseMimeType": true,
}

// checkUnqualified reports a Go file, type member or unexported name that no package of the module has. Without a package name the check can only ask whether any package declares it.
func checkUnqualified(index map[string]*goPackage, goFiles map[string]bool, span string) string {
	if goFilePattern.MatchString(span) {
		if !goFiles[span] {
			return "no Go file named " + span
		}
		return ""
	}
	if match := memberPattern.FindStringSubmatch(span); match != nil {
		for _, declared := range index {
			if declared.names[match[1]] && hasMember(index, declared, match[1], match[2], map[string]bool{}) {
				return ""
			}
		}
		return "no type " + match[1] + " with member " + match[2]
	}
	if camelPattern.MatchString(span) && !schemaKeywords[span] {
		name := strings.TrimSuffix(span, "()")
		for _, declared := range index {
			if declared.names[name] {
				return ""
			}
			for _, members := range declared.members {
				if members[name] {
					return ""
				}
			}
		}
		return "no Go name " + name
	}
	return ""
}
