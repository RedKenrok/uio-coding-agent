package output

import "testing"

// TestModernTerminalSupport verifies that modern terminals and -256color/-direct suffixes enable color and emphasis while dumb and empty TERM stay plain.
func TestModernTerminalSupport(t *testing.T) {
	modern := []string{
		"xterm-ghostty",
		"xterm-kitty",
		"alacritty",
		"wezterm",
		"foot",
		"foot-extra",
		"alacritty-direct",
		"xterm-direct",
		"ghostty-256color",
	}
	for _, term := range modern {
		got := terminalSupport(term, "", true, true)
		if !got.supported || !got.color || !got.extended || !got.emphasis {
			t.Errorf("%q: got %+v, want full modern support", term, got)
		}
	}
	for _, plain := range []string{"", "dumb"} {
		got := terminalSupport(plain, "", true, true)
		if got.supported || got.color || got.extended || got.emphasis {
			t.Errorf("%q: got %+v, want plain", plain, got)
		}
	}
}
