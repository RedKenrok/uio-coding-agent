package session

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	yaml "go.yaml.in/yaml/v3"
	"golang.org/x/sys/unix"

	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// Bounds that keep a hostile or damaged SKILL.md from exhausting memory or time while its frontmatter is read and checked.
const (
	frontmatterBytes = 64 << 10
	maxSkillName     = 256
	maxMetadataNodes = 4096
	maxMetadataDepth = 32
)

// skillMetadata is what discovery keeps from a skill's frontmatter, plus the warnings it raised.
type skillMetadata struct {
	Name                   string
	Description            string
	DisableModelInvocation bool
	Warnings               []string
	// Linked is set when the header was read through a symbolic link at SKILL.md itself.
	Linked bool
}

// readMetadata reads and validates the frontmatter of one SKILL.md. Discovery reads only a bounded header because skill bodies can be large or contain binary resources.
func readMetadata(path string) (skillMetadata, error) {
	skillFile, linked, err := openSkill(path)
	if err != nil {
		return skillMetadata{}, errors.New("cannot open skill")
	}
	defer func() { _ = skillFile.Close() }()
	info, err := skillFile.Stat()
	if err != nil {
		return skillMetadata{}, errors.New("cannot inspect skill")
	}
	if !info.Mode().IsRegular() {
		return skillMetadata{}, errors.New("skill must be a regular file")
	}
	header, err := frontmatter(skillFile)
	if err != nil {
		return skillMetadata{}, err
	}
	metadata, err := decodeMetadata(header, filepath.Base(filepath.Dir(path)))
	metadata.Linked = linked
	return metadata, err
}

// openSkill opens a SKILL.md and reports whether its last path component is a symbolic link. The first open refuses to follow a final link, so a plain file is opened in one call and the answer describes the very file whose header is read, with no separate Lstat that a rename could slip between. Any failure retries with links followed and reports a link: macOS fails a final link with ELOOP, and a file that fails for any other reason fails the second open the same way. Reporting a link that is not one only costs the caller a full path walk, never a wrong resolved path.
func openSkill(path string) (*os.File, bool, error) {
	const flags = unix.O_RDONLY | unix.O_NONBLOCK | unix.O_CLOEXEC
	if descriptor, err := unix.Open(path, flags|unix.O_NOFOLLOW, 0); err == nil {
		return os.NewFile(uintptr(descriptor), path), false, nil
	}
	descriptor, err := unix.Open(path, flags, 0)
	if err != nil {
		return nil, false, err
	}
	return os.NewFile(uintptr(descriptor), path), true, nil
}

// frontmatter returns the text between the opening and closing "---" lines at the start of a file, reading at most frontmatterBytes of it.
func frontmatter(source io.Reader) ([]byte, error) {
	reader := bufio.NewReader(io.LimitReader(source, frontmatterBytes+1))
	var header bytes.Buffer
	consumed := 0
	for first := true; ; first = false {
		line, err := reader.ReadString('\n')
		consumed += len(line)
		if consumed > frontmatterBytes {
			return nil, fmt.Errorf("frontmatter exceeds %s", textutil.Size(frontmatterBytes))
		}
		if err != nil && err != io.EOF {
			return nil, errors.New("cannot read frontmatter")
		}
		if first {
			line = strings.TrimPrefix(line, "\xef\xbb\xbf")
		}
		// A delimiter must occupy an unindented line; quoted or indented --- belongs to YAML content.
		delimiter := strings.TrimRight(line, " \t\r\n") == "---"
		if first {
			if !delimiter {
				return nil, errors.New("missing opening frontmatter delimiter")
			}
		} else if delimiter {
			if !utf8.Valid(header.Bytes()) {
				return nil, errors.New("frontmatter is not valid UTF-8")
			}
			return header.Bytes(), nil
		} else {
			header.WriteString(line)
		}
		if err == io.EOF {
			return nil, errors.New("missing closing frontmatter delimiter")
		}
	}
}

// decodeMetadata parses the frontmatter YAML strictly and extracts the skill fields. Problems that make a skill unusable are errors; deviations from conventions only add warnings, so a slightly sloppy skill still works. directory is the skill's folder name, which should equal its name.
func decodeMetadata(header []byte, directory string) (skillMetadata, error) {
	var result skillMetadata
	if len(header) > frontmatterBytes {
		return result, errors.New("frontmatter size limit")
	}
	if !utf8.Valid(header) {
		return result, errors.New("frontmatter is not valid UTF-8")
	}
	var document yaml.Node
	decoder := yaml.NewDecoder(bytes.NewReader(header))
	if err := decoder.Decode(&document); err != nil {
		// Parser messages can quote source values, so only expose location, not arbitrary frontmatter.
		return result, yamlDiagnostic(err)
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return result, errors.New("frontmatter must contain one YAML document")
	}
	if len(document.Content) != 1 || document.Content[0].Kind != yaml.MappingNode {
		return result, errors.New("frontmatter must be a mapping")
	}
	remaining := maxMetadataNodes
	if err := validateNodes(document.Content[0], 0, &remaining); err != nil {
		return result, err
	}
	root := document.Content[0]
	fields := map[string]*yaml.Node{}
	for i := 0; i < len(root.Content); i += 2 {
		fields[root.Content[i].Value] = root.Content[i+1]
	}
	for _, field := range []string{"name", "description"} {
		node := fields[field]
		if !stringNode(node) || strings.TrimSpace(node.Value) == "" {
			return result, fmt.Errorf("%s must be a non-empty string", field)
		}
	}
	result.Name = strings.TrimSpace(textutil.Clean(fields["name"].Value))
	result.Description = strings.TrimSpace(textutil.Clean(fields["description"].Value))
	if result.Name == "" || result.Description == "" {
		return result, errors.New("name and description must remain non-empty after text cleaning")
	}
	if utf8.RuneCountInString(result.Name) > maxSkillName {
		return result, fmt.Errorf("name exceeds %d characters", maxSkillName)
	}
	validName := utf8.RuneCountInString(result.Name) <= 64 && !strings.HasPrefix(result.Name, "-") && !strings.HasSuffix(result.Name, "-") && !strings.Contains(result.Name, "--")
	for _, character := range result.Name {
		if character != '-' && !unicode.IsDigit(character) && (!unicode.IsLetter(character) || unicode.IsUpper(character) || unicode.IsTitle(character)) {
			validName = false
		}
	}
	if !validName {
		result.Warnings = append(result.Warnings, "name does not follow skill naming conventions")
	}
	if result.Name != directory {
		result.Warnings = append(result.Warnings, "name differs from skill directory")
	}
	if utf8.RuneCountInString(result.Description) > 1024 {
		const marker = " [description truncated]"
		runes := []rune(result.Description)
		result.Description = string(runes[:1024-len(marker)]) + marker
		result.Warnings = append(result.Warnings, "skill description truncated at 1024 characters")
	}
	for i := 0; i < len(root.Content); i += 2 {
		key, value := root.Content[i].Value, root.Content[i+1]
		switch key {
		case "name", "description":
		case "disable-model-invocation":
			// Invalid visibility flags must not accidentally advertise a manual-only workflow.
			if value.Kind != yaml.ScalarNode || value.Tag != "!!bool" {
				return result, errors.New("disable-model-invocation must be a boolean")
			}
			result.DisableModelInvocation = strings.EqualFold(value.Value, "true")
		case "license", "compatibility", "allowed-tools":
			if !stringNode(value) || key == "compatibility" && utf8.RuneCountInString(value.Value) > 500 {
				result.Warnings = append(result.Warnings, "invalid optional "+key+" ignored")
			}
		case "metadata":
			valid := value.Kind == yaml.MappingNode
			for _, entry := range value.Content {
				if !stringNode(entry) {
					valid = false
				}
			}
			if !valid {
				result.Warnings = append(result.Warnings, "invalid optional metadata ignored")
			}
		default:
			// Unknown client extensions are inert and their names are not copied into diagnostics.
			result.Warnings = append(result.Warnings, "unknown skill field ignored")
		}
	}
	return result, nil
}

// stringNode reports whether a YAML node is a plain string scalar, which excludes numbers, booleans and null.
func stringNode(node *yaml.Node) bool {
	return node != nil && node.Kind == yaml.ScalarNode && node.Tag == "!!str"
}

// validateNodes checks a YAML tree against the size and feature limits: bounded depth and node count, no anchors, aliases or explicit tags, and unique string keys. It inspects nodes instead of decoding into strings so YAML coercion and duplicate keys cannot hide ambiguous metadata.
func validateNodes(node *yaml.Node, depth int, remaining *int) error {
	*remaining = *remaining - 1
	if depth > maxMetadataDepth || *remaining < 0 {
		return errors.New("YAML structure limit exceeded")
	}
	if node.Kind == yaml.AliasNode || node.Anchor != "" {
		return fmt.Errorf("YAML anchors and aliases are unsupported at line %d", node.Line+1)
	}
	if node.Style&yaml.TaggedStyle != 0 {
		return fmt.Errorf("explicit YAML tags are unsupported at line %d", node.Line+1)
	}
	if node.Kind == yaml.MappingNode {
		seen := map[string]bool{}
		for i := 0; i < len(node.Content); i += 2 {
			key := node.Content[i]
			if !stringNode(key) || key.Value == "<<" {
				return fmt.Errorf("YAML mapping keys must be strings without merges at line %d", key.Line+1)
			}
			if seen[key.Value] {
				return fmt.Errorf("duplicate YAML key at line %d", key.Line+1)
			}
			seen[key.Value] = true
		}
	}
	for _, child := range node.Content {
		if err := validateNodes(child, depth+1, remaining); err != nil {
			return err
		}
	}
	return nil
}

// yamlDiagnostic reduces a YAML parser error to its line number, because the parser's message can quote the source text.
func yamlDiagnostic(err error) error {
	message := err.Error()
	// Extract only numeric line information from the parser's otherwise potentially sensitive message.
	var line int
	if _, operationErr := fmt.Sscanf(message, "yaml: line %d:", &line); operationErr == nil {
		return fmt.Errorf("invalid YAML at line %d", line+1)
	}
	return errors.New("invalid YAML")
}
