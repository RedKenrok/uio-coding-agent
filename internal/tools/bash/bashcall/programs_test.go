package bashcall

import (
	"reflect"
	"testing"
)

// TestEdits protects the recognition of commands that change files. Text that only looks like an edit must not count: quoted text, comments, arithmetic, output sent to another open file or to a device, and options that only report.
func TestEdits(t *testing.T) {
	for command, want := range map[string]bool{
		"apply_patch <<'EOF'\n*** Begin Patch\nEOF":       true,
		"git apply --recount <<'EOF'\n--- a/x\nEOF":       true,
		"git -C lib apply change.patch":                   true,
		"git apply --check change.patch":                  false,
		"patch -N -p1 < change.patch":                     true,
		"patch --dry-run < change.patch":                  false,
		"cd lib && sed -i '' 's/a/b/' x":                  true,
		"sed -Ei.bak s/a/b/ x":                            true,
		"sed -n '/-i/p' x":                                false,
		"/usr/bin/perl -0pi -e 's/a/b/' x":                true,
		"perl -ne 'print if /x/' x":                       false,
		"sd old new x":                                    true,
		"sd -p old new x":                                 false,
		"rg -l old | xargs sed -i '' s/old/new/":          true,
		"rg -l old | xargs sed -n 1p":                     false,
		"find . -name '*.go' -exec sed -i '' s/a/b/ {} +": true,
		"printf 'x' > file":                               true,
		"printf 'x'>>file":                                true,
		"LANG=C make &> log":                              true,
		"cat <<'EOF' > file\nx\nEOF":                      true,
		"cat <<EOF\na > b\nsed -i x\nEOF":                 false,
		"make 2>&1 | tail -5":                             false,
		"make >/dev/null 2>/dev/null":                     false,
		"make 2>errors.txt":                               true,
		"make | tee log":                                  true,
		"make | tee /dev/stderr":                          false,
		"echo 'a > b' \"c > d\" e\\>f # > g":              false,
		"[[ a > b ]] && echo $((3 > 2))":                  false,
		"if (( 3 > 2 )); then ls; fi":                     false,
		"for f in *.sh; do sed -i '' s/a/b/ \"$f\"; done": true,
		"rg 'sed -i' docs":                                false,
		"sudo -u me sed -i '' s/a/b/ x":                   true,
		"env -i A=b sed -i x":                             true,
		"timeout -k 5 5 sed -i '' s/a/b/ x":               true,
		"gsed -zi x f":                                    true,
		"command -v apply_patch":                          false,
		"git log --grep apply":                            false,
		"find . -name patch":                              false,
		"[[ -n $a && $a > $b ]] || ls":                    false,
		"[[ -n $a ]] && ls > list":                        true,
		"":                                                false,
	} {
		if got := Edits(command); got != want {
			t.Errorf("%q: got %v, want %v; read as %q", command, got, want, Programs(command))
		}
	}
}

// TestPrograms protects what the counts of the evaluation read from a command: the words without quotes and prefixes, the files written, and the heredoc of the right program.
func TestPrograms(t *testing.T) {
	command := "cd 'my dir' && LANG=C cat <<A > out.txt; cat <<-B | wc -l\none\nA\n\ttwo\n\tB\nsh ./test.sh \\\n  --all \"a \\\" b\""
	want := []Program{
		{Words: []string{"cd", "my dir"}},
		{Words: []string{"cat"}, Outputs: []string{"out.txt"}, Input: "one\n"},
		{Words: []string{"cat"}, Input: "two\n"},
		{Words: []string{"wc", "-l"}},
		{Words: []string{"sh", "./test.sh", "--all", `a " b`}},
	}
	if got := Programs(command); !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	// Broken commands must end, whatever they hold.
	for _, broken := range []string{"'", "\"", "\\", "<<", "<<EOF", "cat <<EOF\nx", ">", "$((", "((", "a 2>", "<(", "\"\\"} {
		Programs(broken)
	}
}
