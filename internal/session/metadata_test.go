package session

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

// TestMetadataYAML protects the restricted YAML reading of skill headers: scalar styles decode as YAML specifies, ambiguous constructs (anchors, merges, tags, duplicate keys, several documents) are rejected, optional fields only warn, and no error repeats the header content.
func TestMetadataYAML(t *testing.T) {
	cases := []struct {
		name    string
		header  string
		want    string
		reject  string
		warning string
	}{
		{"plain", "name: demo\ndescription: Read files # comment\n", "Read files", "", ""},
		{"single-quoted", "name: demo\ndescription: 'It''s useful: # text'\n", "It's useful: # text", "", ""},
		{"double-quoted", "name: demo\ndescription: \"Read\\nfiles\\u0021\"\n", "Read\nfiles!", "", ""},
		{"literal", "name: demo\ndescription: |\n  one\n  two\n", "one\ntwo", "", ""},
		{"literal-strip", "name: demo\ndescription: |-\n  one\n\n  two\n", "one\n\ntwo", "", ""},
		{"literal-keep", "name: demo\ndescription: |+\n  one\n\n", "one", "", ""},
		{"folded", "name: demo\ndescription: >-\n  one\n  two\n", "one two", "", ""},
		{"quoted-lines", "name: demo\ndescription: \"one\n  two\"\n", "one two", "", ""},
		{"quoted-marker", "name: demo\ndescription: '---'\n", "---", "", ""},
		{"indented-marker", "name: demo\ndescription: |\n  ---\n  text\n", "---\ntext", "", ""},
		{"quoted-bool", "name: demo\ndescription: 'true'\n", "true", "", ""},
		{"quoted-number", "name: demo\ndescription: '123'\n", "123", "", ""},
		{"yaml11-plain", "name: demo\ndescription: on\n", "on", "", ""},
		{"utf8", "name: demo\ndescription: 日本語\n", "日本語", "", ""},
		{"optional", "name: demo\ndescription: text\nlicense: MIT\ncompatibility: Linux\nallowed-tools: Bash(rg:*)\nmetadata:\n  version: '1'\n", "text", "", ""},
		{"extension", "name: demo\ndescription: text\ntitle: Friendly title\n", "text", "", "unknown"},
		{"invalid-optional", "name: demo\ndescription: text\nlicense: [MIT]\n", "text", "", "invalid optional license"},
		{"invalid-metadata", "name: demo\ndescription: text\nmetadata:\n  version: 1\n", "text", "", "invalid optional metadata"},
		{"invalid-compatibility", "name: demo\ndescription: text\ncompatibility: " + strings.Repeat("x", 501) + "\n", "text", "", "invalid optional compatibility"},
		{"duplicate-required", "name: demo\nname: second\ndescription: text\n", "", "duplicate", ""},
		{"duplicate-optional", "name: demo\ndescription: text\nlicense: MIT\nlicense: BSD\n", "", "duplicate", ""},
		{"duplicate-nested", "name: demo\ndescription: text\nmetadata:\n  version: '1'\n  version: '2'\n", "", "duplicate", ""},
		{"null", "name: demo\ndescription: null\n", "", "description", ""},
		{"number", "name: demo\ndescription: 123\n", "", "description", ""},
		{"bool", "name: demo\ndescription: true\n", "", "description", ""},
		{"list", "name: demo\ndescription: [text]\n", "", "description", ""},
		{"map", "name: demo\ndescription: {text: value}\n", "", "description", ""},
		{"blank", "name: demo\ndescription: '   '\n", "", "description", ""},
		{"missing-name", "title: demo\ndescription: text\n", "", "name", ""},
		{"missing-description", "name: demo\n", "", "description", ""},
		{"wrong-name-type", "name: false\ndescription: text\n", "", "name", ""},
		{"trimmed", "name: ' demo '\ndescription: ' text '\n", "text", "", ""},
		{"root-list", "- name: demo\n", "", "mapping", ""},
		{"empty-root", "", "", "invalid YAML", ""},
		{"colon", "name: demo\ndescription: text: bad\n", "", "invalid YAML at line", ""},
		{"alias", "name: &n demo\ndescription: *n\n", "", "anchors", ""},
		{"merge", "name: demo\ndescription: text\n<<: {x: y}\n", "", "merges", ""},
		{"tag", "name: demo\ndescription: !custom text\n", "", "tags", ""},
		{"explicit-string-tag", "name: demo\ndescription: !!str text\n", "", "tags", ""},
		{"multiple-documents", "name: demo\ndescription: text\n---\nx: y\n", "", "one YAML document", ""},
		{"unterminated-quote", "name: demo\ndescription: 'PRIVATE CONTENT\n", "", "invalid YAML", ""},
		{"clean-empty", "name: demo\ndescription: \"\\e[31m\\e[0m\"\n", "", "cleaning", ""},
		{"name-too-long", "name: " + strings.Repeat("a", 257) + "\ndescription: text\n", "", "256", ""},
		{"uppercase-compatible", "name: Demo\ndescription: text\n", "text", "", "naming"},
		{"hyphen-compatible", "name: -demo--\ndescription: text\n", "text", "", "naming"},
		{"unicode-compatible", "name: 日本語\ndescription: text\n", "text", "", "directory"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			metadata, err := decodeMetadata([]byte(testCase.header), "demo")
			if testCase.reject != "" {
				if err == nil || !strings.Contains(err.Error(), testCase.reject) {
					t.Fatalf("error=%v want %s", err, testCase.reject)
				}
				return
			}
			if err != nil || metadata.Description != testCase.want {
				t.Fatalf("got=%q err=%v want=%q", metadata.Description, err, testCase.want)
			}
			if testCase.warning != "" && !strings.Contains(strings.Join(metadata.Warnings, ";"), testCase.warning) {
				t.Fatal(metadata.Warnings)
			}
			if testCase.warning == "" && len(metadata.Warnings) > 0 {
				t.Fatal(metadata.Warnings)
			}
		})
	}
}

// TestMetadataCharacterLimits protects the name and description limits: an overlong name only warns, and an overlong description is cut at its limit with a visible marker.
func TestMetadataCharacterLimits(t *testing.T) {
	for _, length := range []int{64, 65} {
		name := strings.Repeat("a", length)
		metadata, err := decodeMetadata([]byte("name: "+name+"\ndescription: text\n"), name)
		if err != nil || (len(metadata.Warnings) > 0) != (length > 64) {
			t.Fatal(length, metadata, err)
		}
	}
	for _, length := range []int{1024, 1025} {
		metadata, err := decodeMetadata([]byte("name: demo\ndescription: "+strings.Repeat("日", length)+"\n"), "demo")
		if err != nil || utf8.RuneCountInString(metadata.Description) != 1024 {
			t.Fatal(length, err)
		}
		if (len(metadata.Warnings) > 0) != (length > 1024) {
			t.Fatal(metadata.Warnings)
		}
		if length > 1024 && !strings.HasSuffix(metadata.Description, "[description truncated]") {
			t.Fatal("missing marker")
		}
	}
}

// TestFrontmatterBoundaries protects how the header is cut from a skill file: the accepted delimiter spellings, the size limit, a read failure that hides the underlying error, and that reading stops early instead of consuming the whole body.
func TestFrontmatterBoundaries(t *testing.T) {
	valid := "---\nname: demo\ndescription: text\n---\n"
	for _, text := range []string{valid, strings.ReplaceAll(valid, "\n", "\r\n"), "\xef\xbb\xbf" + valid, strings.ReplaceAll(valid, "---\n", "--- \t\n"), strings.TrimSuffix(valid, "\n"), valid + "\xff" + strings.Repeat("x", 1<<20)} {
		header, err := frontmatter(strings.NewReader(text))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = decodeMetadata(header, "demo"); err != nil {
			t.Fatal(err)
		}
	}
	for _, text := range []string{"", "  ---\nname: demo\n---\n", "---\nname: demo\n", "---\nname: demo\ndescription: \xff\n---\n"} {
		if _, err := frontmatter(strings.NewReader(text)); err == nil {
			t.Fatal("invalid header accepted")
		}
	}
	for _, extra := range []int{0, 1} {
		prefix := "---\nname: demo\ndescription: text\n#"
		text := prefix + strings.Repeat("x", frontmatterBytes-len(prefix)-5+extra) + "\n---\n"
		header, err := frontmatter(strings.NewReader(text))
		if extra == 1 {
			if err == nil || !strings.Contains(err.Error(), "exceeds") {
				t.Fatal(err)
			}
		} else if err != nil {
			t.Fatal(err)
		} else if _, err = decodeMetadata(header, "demo"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := frontmatter(strings.NewReader("---\n" + strings.Repeat("x", frontmatterBytes))); err == nil {
		t.Fatal("huge line accepted")
	}
	if _, err := frontmatter(errorReader{}); err == nil || err.Error() != "cannot read frontmatter" {
		t.Fatal(err)
	}
	reader := &countReader{Reader: strings.NewReader(valid + strings.Repeat("x", 1<<20))}
	if _, err := frontmatter(reader); err != nil {
		t.Fatal(err)
	}
	if reader.bytes > 8192 {
		t.Fatal("body consumed", reader.bytes)
	}
}

// errorReader fails every read with a message that must never reach the user.
type errorReader struct{}

// Read always fails.
func (errorReader) Read([]byte) (int, error) { return 0, errors.New("sensitive failure") }

// countReader counts the bytes read through it, so a test can show that a caller stopped reading early.
type countReader struct {
	io.Reader
	bytes int
}

// Read reads from the wrapped reader and adds the bytes returned to the total.
func (counter *countReader) Read(buffer []byte) (int, error) {
	count, err := counter.Reader.Read(buffer)
	counter.bytes += count
	return count, err
}

// TestMetadataFiles protects the file kinds a skill may be: a missing file and a directory are errors, and a symbolic link to a regular file is accepted.
func TestMetadataFiles(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "SKILL.md")
	if _, err := readMetadata(path); err == nil {
		t.Fatal("missing file accepted")
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := readMetadata(path); err == nil || !strings.Contains(err.Error(), "regular") {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(directory, "target")
	if err := os.WriteFile(target, []byte("---\nname: demo\ndescription: text\n---\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if _, err := readMetadata(path); err != nil {
		t.Fatal("existing symlink behavior changed", err)
	}
}

// TestMetadataFIFO protects discovery from blocking on a named pipe named like a skill. The check runs in a child process with a timeout, because the failure it guards against is a hang.
func TestMetadataFIFO(t *testing.T) {
	if path := os.Getenv("SKILL_FIFO_FIXTURE"); path != "" {
		if _, err := readMetadata(path); err == nil || !strings.Contains(err.Error(), "regular") {
			t.Fatal(err)
		}
		if _, err := skillEntries(path); err == nil {
			t.Fatal("FIFO accepted as skill directory")
		}
		return
	}
	path := filepath.Join(t.TempDir(), "SKILL.md")
	if err := unix.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMetadataFIFO$")
	command.Env = append(os.Environ(), "SKILL_FIFO_FIXTURE="+path)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("FIFO discovery blocked or failed: %v %s", err, output)
	}
}

// TestMetadataUnreadableFile protects the error for a file that cannot be opened: it is generic, so the reason and path details stay out of the catalog.
func TestMetadataUnreadableFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read files without read permission")
	}
	path := filepath.Join(t.TempDir(), "SKILL.md")
	if err := os.WriteFile(path, []byte("---\nname: demo\ndescription: text\n---\n"), 0000); err != nil {
		t.Fatal(err)
	}
	if _, err := readMetadata(path); err == nil || err.Error() != "cannot open skill" {
		t.Fatal(err)
	}
}

// TestMetadataStructureLimits protects the parser from hostile headers that nest too deeply or hold too many nodes.
func TestMetadataStructureLimits(t *testing.T) {
	for _, header := range []string{
		"name: demo\ndescription: text\nextension: " + strings.Repeat("[", 40) + "x" + strings.Repeat("]", 40) + "\n",
		"name: demo\ndescription: text\nextension: [" + strings.Repeat("x,", 4100) + "x]\n",
	} {
		if _, err := decodeMetadata([]byte(header), "demo"); err == nil || !strings.Contains(err.Error(), "structure limit") {
			t.Fatal(err)
		}
	}
}

// TestSkillDiscoveryPolicy protects the catalog rules of one discovery: the nearest skills folder wins over an ancestor's, invalid entries produce a bounded number of warnings, the first of two skills with one name wins, skill bodies never enter the catalog, the skill limit applies and a folder with too many entries is cut with a warning.
func TestSkillDiscoveryPolicy(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".git", "config"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, ".git", "objects"), 0700); err != nil {
		t.Fatal(err)
	}
	subdirectory := filepath.Join(root, "sub")
	if err := os.Mkdir(subdirectory, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(base, folder, name, description string) {
		t.Helper()
		skillDirectory := filepath.Join(base, ".agents/skills", folder)
		if err := os.MkdirAll(skillDirectory, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(skillDirectory, "SKILL.md"), []byte("---\nname: "+name+"\ndescription: "+description+"\n---\nSECRET BODY"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(root, "ancestor", "ancestor", "text")
	for i := 0; i < 40; i++ {
		write(subdirectory, fmt.Sprintf("bad-%02d", i), "bad", "[text]")
	}
	discovered, err := discover(subdirectory, true)
	if err != nil || len(discovered.Skills) != 1 || discovered.Skills[0].Name != "ancestor" {
		t.Fatal(discovered, err)
	}
	if len(discovered.Warnings) != 33 || discovered.Warnings[32] != "additional skill warnings suppressed" {
		t.Fatal(discovered.Warnings)
	}
	write(subdirectory, "a", "shared", "first")
	write(subdirectory, "b", "shared", "second")
	write(subdirectory, "c", "other", "third")
	discovered, err = discover(subdirectory, true)
	if err != nil || len(discovered.Skills) != 2 || discovered.Skills[0].Description != "first" || discovered.Skills[1].Name != "other" {
		t.Fatal(discovered, err)
	}
	for _, skill := range discovered.Skills {
		if strings.Contains(skill.Description, "SECRET BODY") {
			t.Fatal("body disclosed")
		}
	}
	for _, limit := range []int{0, 1} {
		discovered, err = discoverLimits(subdirectory, true, 65536, limit)
		if err != nil || len(discovered.Skills) != limit {
			t.Fatal(discovered, err)
		}
	}
	for i := 0; i < 2001; i++ {
		entryDirectory := filepath.Join(root, "large/.agents/skills", fmt.Sprintf("entry-%04d", i))
		if err = os.MkdirAll(entryDirectory, 0700); err != nil {
			t.Fatal(err)
		}
	}
	discovered, err = discover(filepath.Join(root, "large"), true)
	if err != nil || len(discovered.Skills) != 1 || discovered.Skills[0].Name != "ancestor" || !strings.Contains(strings.Join(discovered.Warnings, ";"), "2000 entries") {
		t.Fatal(discovered, err)
	}
}

// FuzzMetadata protects the header reader against arbitrary bytes: it must not panic, and any header it accepts yields a non-empty valid name and a description within the limit.
func FuzzMetadata(f *testing.F) {
	for _, seed := range []string{"---\nname: demo\ndescription: text\n---\nbody", "---\nname: demo\ndescription: >\n  one\n  two\n---\n", "---\nname: &x demo\ndescription: *x\n---\n"} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > frontmatterBytes+1 {
			return
		}
		header, err := frontmatter(bytes.NewReader(data))
		if err == nil {
			metadata, err := decodeMetadata(header, "demo")
			if err == nil && (metadata.Name == "" || metadata.Description == "" || !utf8.ValidString(metadata.Name+metadata.Description) || utf8.RuneCountInString(metadata.Description) > 1024) {
				t.Fatal("invalid parsed metadata")
			}
		}
		_, _ = decodeMetadata(data, "demo")
	})
}

// BenchmarkMetadataDecode measures decoding a header of normal, maximum and invalid content, to catch a slowdown of the YAML reader.
func BenchmarkMetadataDecode(b *testing.B) {
	for _, count := range []int{1, 10, 100} {
		for _, kind := range []string{"normal", "maximum", "invalid"} {
			b.Run(fmt.Sprintf("%s/%d", kind, count), func(b *testing.B) {
				header := []byte("name: demo\ndescription: Read files\n")
				if kind == "maximum" {
					header = append(header, []byte("#"+strings.Repeat("x", frontmatterBytes-len(header)-10)+"\n")...)
				}
				if kind == "invalid" {
					header = []byte("name: demo\ndescription: invalid: colon\n")
				}
				b.ReportAllocs()
				for b.Loop() {
					for i := 0; i < count; i++ {
						_, _ = decodeMetadata(header, "demo")
					}
				}
			})
		}
	}
}

// TestReviewedSkillFixtures runs the reader over the skill files in testdata/skills, which stand for real-world headers, and checks each decodes to the expected description or fails with the expected error that never repeats private content.
func TestReviewedSkillFixtures(t *testing.T) {
	for _, testCase := range []struct {
		name   string
		want   string
		reject string
	}{{"quoted", "Read files: decode \"quotes\" and # symbols.", ""}, {"folded", "Review files when asked.", ""}, {"literal", "First line\n---\nLast line", ""}, {"compatible", "Review files when asked.", ""}, {"duplicate", "", "duplicate"}, {"alias", "", "anchors"}, {"invalid", "", "invalid YAML"}} {
		t.Run(testCase.name, func(t *testing.T) {
			data, err := os.ReadFile("../../testdata/skills/" + testCase.name + ".md")
			if err != nil {
				t.Fatal(err)
			}
			directory := filepath.Join(t.TempDir(), testCase.name)
			if err = os.Mkdir(directory, 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(directory, "SKILL.md")
			if err = os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			metadata, err := readMetadata(path)
			if testCase.reject != "" {
				if err == nil || !strings.Contains(err.Error(), testCase.reject) || strings.Contains(err.Error(), "PRIVATE") {
					t.Fatal(err)
				}
				return
			}
			if err != nil || metadata.Description != testCase.want {
				t.Fatal(metadata, err)
			}
			if testCase.name == "compatible" && len(metadata.Warnings) != 3 {
				t.Fatal(metadata.Warnings)
			}
		})
	}
}

// BenchmarkMetadataDiscovery measures a whole discovery over catalogs of several sizes.
func BenchmarkMetadataDiscovery(b *testing.B) {
	for _, count := range []int{0, 1, 10, 100} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			directory := b.TempDir()
			for i := 0; i < count; i++ {
				name := fmt.Sprintf("skill-%03d", i)
				path := filepath.Join(directory, ".agents/skills", name)
				if err := os.MkdirAll(path, 0700); err != nil {
					b.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(path, "SKILL.md"), []byte("---\nname: "+name+"\ndescription: Read files\n---\nBODY"), 0600); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportAllocs()
			for b.Loop() {
				if _, err := discover(directory, true); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkMetadataRead measures reading one skill file of normal, maximum and invalid content from disk.
func BenchmarkMetadataRead(b *testing.B) {
	for _, count := range []int{1, 10, 100} {
		for _, kind := range []string{"normal", "maximum", "invalid"} {
			b.Run(fmt.Sprintf("%s/%d", kind, count), func(b *testing.B) {
				directory := filepath.Join(b.TempDir(), "demo")
				if err := os.Mkdir(directory, 0700); err != nil {
					b.Fatal(err)
				}
				path := filepath.Join(directory, "SKILL.md")
				text := "---\nname: demo\ndescription: Read files\n---\nBODY"
				if kind == "maximum" {
					prefix := "---\nname: demo\ndescription: Read files\n#"
					text = prefix + strings.Repeat("x", frontmatterBytes-len(prefix)-5) + "\n---\nBODY"
				}
				if kind == "invalid" {
					text = "---\nname: demo\ndescription: invalid: colon\n---\nBODY"
				}
				if err := os.WriteFile(path, []byte(text), 0600); err != nil {
					b.Fatal(err)
				}
				b.ReportAllocs()
				for b.Loop() {
					for i := 0; i < count; i++ {
						_, _ = readMetadata(path)
					}
				}
			})
		}
	}
}

// TestSkillCandidateBudgetRetainsUsableEntry protects the budget for invalid entries: a large number of broken skills in the nearest folders must not crowd out a usable skill in an ancestor, and the warnings stay bounded.
func TestSkillCandidateBudgetRetainsUsableEntry(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".git", "config"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, ".git", "objects"), 0700); err != nil {
		t.Fatal(err)
	}
	subdirectory := filepath.Join(root, "sub")
	for _, base := range []string{root, subdirectory} {
		for i := 0; i < 1000; i++ {
			directory := filepath.Join(base, ".agents/skills", fmt.Sprintf("bad-%04d", i))
			if err := os.MkdirAll(directory, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(directory, "SKILL.md"), []byte("invalid"), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	valid := filepath.Join(root, ".agents/skills/a-valid")
	if err := os.Mkdir(valid, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(valid, "SKILL.md"), []byte("---\nname: a-valid\ndescription: text\n---\n"), 0600); err != nil {
		t.Fatal(err)
	}
	discovered, err := discover(subdirectory, true)
	if err != nil || len(discovered.Skills) != 1 || discovered.Skills[0].Name != "a-valid" {
		t.Fatal("budget discarded a usable catalog", discovered, err)
	}
	if len(discovered.Warnings) != 33 {
		t.Fatal("unbounded diagnostics", discovered.Warnings)
	}
}

// TestExactSkillFilename protects that only a file named exactly SKILL.md is a skill, so a lowercase skill.md is ignored on filesystems that tell the two names apart.
func TestExactSkillFilename(t *testing.T) {
	root := t.TempDir()
	directory := filepath.Join(root, ".agents/skills/demo")
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "skill.md"), []byte("---\nname: demo\ndescription: text\n---\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// Case-insensitive filesystems resolve SKILL.md to the same file, so only distinct-path filesystems can exercise this rule.
	if _, err := os.Stat(filepath.Join(directory, "SKILL.md")); err == nil {
		t.Skip("case-insensitive filesystem")
	}
	discovered, err := discover(root, true)
	if err != nil || len(discovered.Skills) != 0 {
		t.Fatal("lowercase filename discovered", discovered, err)
	}
}
