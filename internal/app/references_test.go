package app

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/cli"
	"github.com/RedKenrok/uio-coding-agent/internal/delegate"
)

// TestExcerptBounds protects the scan budget independently of the size sent to the model.
func TestExcerptBounds(t *testing.T) {
	long := strings.Repeat("x", 8192)
	file := fileReference{first: 2, last: 2}
	for _, test := range []struct {
		source    string
		budget    int64
		remaining int
		want      string
	}{
		{long + "\nλ\r\nmore", 8197, 4, "λ\r\n"},
		{"skip\n" + long, 8197, 8192, long},
		{"skip\n" + long, 8197, 8191, ""},
		{long + "\nx", 8193, 10, ""},
		{"skip\n", 100, 10, ""},
	} {
		data, err := excerpt(strings.NewReader(test.source), file, test.remaining, &test.budget)
		if string(data) != test.want || (err != nil) != (test.want == "") {
			t.Fatalf("got %d bytes, %v", len(data), err)
		}
	}
}

// TestReferenceOptIn protects literal prompts and email addresses, even beside escaped references.
func TestReferenceOptIn(t *testing.T) {
	options := cli.Options{Prompt: "a@b.test (@file:2), @@skip"}
	original := options.Prompt
	references, err := promptReferences(&options, "")
	if err != nil || len(references) != 0 || options.Prompt != original {
		t.Fatal(options, references, err)
	}
	options.References = true
	references, err = promptReferences(&options, "")
	if err != nil || len(references) != 1 || references[0].path != "file" || references[0].first != 2 || options.Prompt != "a@b.test (@file:2), @skip" {
		t.Fatal(options, references, err)
	}
}

// TestDelegatedReferences ensures a line suffix cannot conceal a file outside the parent's read permissions.
func TestDelegatedReferences(t *testing.T) {
	directory, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	limits := delegate.Limits{Write: []string{directory}}
	for _, arguments := range [][]string{{"-f", "/etc/hosts:1", "read"}, {"--references", "read @/etc/hosts:1"}} {
		request := delegate.Request{Directory: directory, Arguments: arguments}
		if err := delegationCheck(&request, limits); err == nil || !strings.Contains(err.Error(), "cannot read") {
			t.Fatal(arguments, err)
		}
	}
}
