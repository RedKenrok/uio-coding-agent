package doccheck

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRepositoryLinks runs the checker over the real repository documentation so a broken link or anchor fails the build. UIO_DOC_CHECK_ROOT lets a caller point it at another checkout.
func TestRepositoryLinks(t *testing.T) {
	root := os.Getenv("UIO_DOC_CHECK_ROOT")
	if root == "" {
		root = "../.."
	}
	if err := Check(root); err != nil {
		t.Fatal(err)
	}
}

// TestMarkdownContracts protects the link rules on a small generated tree: reference links, heading anchors (duplicates, Unicode, entities), percent-encoded paths and images resolve, while links inside fenced code blocks are ignored.
func TestMarkdownContracts(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		"README.md":     "# Index\n\n[reference][ref]\n\n[ref]: guide.md#hello-code\n\n```md\n[example](missing.md)\n```\n\n![asset](image.svg)\n",
		"guide.md":      "# Hello `code`!\n\n## Duplicate\n\n## Duplicate\n\n## Résumé &amp; café\n\n[unicode](#résumé--café)\n[second](#duplicate-1)\n[encoded](space%20name.md#title)\n",
		"space name.md": "# Title\n",
		"image.svg":     "<svg/>\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := Check(root); err != nil {
		t.Fatal(err)
	}
	dependencies, err := Files(root, []string{"README.md"})
	if err != nil {
		t.Fatal(err)
	}
	if len(dependencies) != 4 {
		t.Fatalf("dependencies: %v", dependencies)
	}
	for _, broken := range []string{"[bad](missing.md)", "[bad](guide.md#absent)", "[bad](../outside.md)", "![bad](missing.svg)"} {
		if err := os.WriteFile(filepath.Join(root, "bad.md"), []byte(broken), 0600); err != nil {
			t.Fatal(err)
		}
		if err := Check(root); err == nil || !strings.Contains(err.Error(), "bad.md") {
			t.Fatalf("accepted %s: %v", broken, err)
		}
	}
}
