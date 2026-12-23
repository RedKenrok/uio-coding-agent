package main

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/doccheck"
)

// TestReleaseBuildHasNoTestHooks fails when a release build of uio would link the fake tool or read a UIO_TEST_ variable. Those hooks belong behind the uio_test build tag: a release binary that honored UIO_TEST_LIMITS, for example, would let the environment change its safety bounds. The fake provider is allowed, because the release smoke test and the Homebrew formula test answer through fake/echo.
func TestReleaseBuildHasNoTestHooks(t *testing.T) {
	command := exec.Command("go", "list", "-deps", "-tags", "sqlite_omit_load_extension", "-f", "{{.ImportPath}}\t{{.Dir}}\t{{join .GoFiles \" \"}}", "github.com/RedKenrok/uio-coding-agent/cmd/uio")
	listed, err := command.Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(listed)), "\n") {
		fields := strings.Split(line, "\t")
		if len(fields) != 3 || !strings.HasPrefix(fields[0], "github.com/RedKenrok/uio-coding-agent/") {
			continue
		}
		if fields[0] == "github.com/RedKenrok/uio-coding-agent/internal/tools/fake" {
			t.Errorf("a release build links %s", fields[0])
		}
		for _, name := range strings.Fields(fields[2]) {
			source, err := os.ReadFile(filepath.Join(fields[1], name))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(source), "\"UIO_TEST_") || strings.Contains(string(source), "__fake_tool\"") {
				t.Errorf("%s/%s is part of a release build and names a test hook", fields[0], name)
			}
		}
	}
}

// TestArchiveChecksumsAndFormula protects the release contract: the checksum file matches the archive, the archive holds the binary, the licenses, the completions and every linked documentation page, packaging is deterministic, and invalid versions or credentialed base URLs are refused.
func TestArchiveChecksumsAndFormula(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	for _, path := range []string{"README.md", "docs/README.md", "docs/reference/commands.md", "docs/technical/storage.md", "docs/technical/performance/findings.md", "docs/plans/README.md", "docs/plans/release-acceptance.md", "docs/feature_request.md", "LICENSE", "THIRD_PARTY_NOTICES", "man/uio.1", "completions/uio.bash", "completions/_uio", "completions/uio.fish", "dist/uio-darwin-arm64"} {
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("fixture "+path), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile("docs/technical/storage.md", []byte("# Storage\n\n[asset](../../evidence.json) [license](../../LICENSE)\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("evidence.json", []byte("{}"), 0644); err != nil {
		t.Fatal(err)
	}
	base := "https://github.com/RedKenrok/uio-coding-agent/releases/download/v1.0.0"

	if err := run("1.0.0", base, "dist"); err != nil {
		t.Fatal(err)
	}
	manifest, err := os.ReadFile("dist/SHA256SUMS")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(manifest)), "\n") {
		fields := strings.Fields(line)
		archiveBytes, err := os.ReadFile(filepath.Join("dist", fields[1]))
		if err != nil {
			t.Fatal(err)
		}
		if fmt.Sprintf("%x", sha256.Sum256(archiveBytes)) != fields[0] {
			t.Fatal("bad checksum")
		}
		archiveFile, err := os.Open(filepath.Join("dist", fields[1]))
		if err != nil {
			t.Fatal(err)
		}
		gzipReader, err := gzip.NewReader(archiveFile)
		if err != nil {
			t.Fatal(err)
		}
		tarReader := tar.NewReader(gzipReader)
		found := map[string]bool{}
		extracted := t.TempDir()
		for {
			header, err := tarReader.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			if found[header.Name] {
				t.Fatal("archive holds a name twice", header.Name)
			}
			found[header.Name] = true
			if header.Name == "uio" && header.Mode != 0755 {
				t.Fatal("binary not executable")
			}
			if strings.HasPrefix(header.Name, "/") || strings.Contains(header.Name, "..") {
				t.Fatal("unsafe archive path")
			}
			if err := os.MkdirAll(filepath.Dir(filepath.Join(extracted, header.Name)), 0755); err != nil {
				t.Fatal(err)
			}
			content, err := io.ReadAll(tarReader)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(extracted, header.Name), content, 0644); err != nil {
				t.Fatal(err)
			}

		}
		if err := doccheck.Check(extracted); err != nil {
			t.Fatal(err)
		}
		if !found["evidence.json"] {
			t.Fatal("missing linked documentation asset")
		}
		// Closing an already consumed or closed handle cannot affect the result.
		_ = gzipReader.Close()
		// The result of the operation is already determined, so closing this handle is cleanup only.
		_ = archiveFile.Close()
		for _, path := range []string{"uio", "docs/README.md", "docs/reference/commands.md", "docs/technical/storage.md", "docs/technical/performance/findings.md", "docs/plans/README.md", "docs/plans/release-acceptance.md", "docs/feature_request.md", "man/uio.1", "completions/_uio", "LICENSE", "THIRD_PARTY_NOTICES"} {
			if !found[path] {
				t.Fatal("missing archive input", path)
			}
		}
	}
	if err := run("1.0.0", base, "dist"); err != nil {
		t.Fatal(err)
	}
	again, _ := os.ReadFile("dist/SHA256SUMS")
	if string(again) != string(manifest) {
		t.Fatal("packaging not deterministic")
	}
	formulaText, _ := os.ReadFile("dist/uio.rb")
	for _, part := range []string{base, "https://github.com/RedKenrok/uio-coding-agent", "man1.install \"man/uio.1\"", "bash_completion.install", "fish_completion.install", "prefix.install \"LICENSE\", \"THIRD_PARTY_NOTICES\"", "-darwin-arm64.tar.gz", "depends_on arch: :arm64", "depends_on macos: :tahoe", "test do"} {
		if !strings.Contains(string(formulaText), part) {
			t.Fatal("missing formula part", part)
		}
	}
	// Homebrew's audit fails on a version line that repeats the version in the URL.
	if strings.Contains(string(formulaText), "\n  version ") {
		t.Fatal("formula repeats the version of its URL")
	}
	if err := run("../bad", base, "dist"); err == nil {
		t.Fatal("accepted invalid version")
	}
	if err := run("1.0.0", "https://user:secret@example.com", "dist"); err == nil {
		t.Fatal("accepted credential URL")
	}
}

// TestRepositoryDocumentationArchive packs the real repository documentation and checks that the archive has safe paths, the entry point pages, and links that all resolve inside the extracted tree.
func TestRepositoryDocumentationArchive(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	binary := os.Getenv("UIO_TEST_BINARY")
	if binary == "" {
		binary = filepath.Join(t.TempDir(), "uio")
		if err := os.WriteFile(binary, []byte("packaging fixture"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(t.TempDir(), "docs.tar.gz")
	if err := archive(path, binary); err != nil {
		t.Fatal(err)
	}
	archiveFile, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = archiveFile.Close() }()
	gzipReader, err := gzip.NewReader(archiveFile)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gzipReader.Close() }()
	tarReader := tar.NewReader(gzipReader)
	extracted := t.TempDir()
	for {
		header, err := tarReader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if !filepath.IsLocal(header.Name) {
			t.Fatal("unsafe archive path", header.Name)
		}
		destination := filepath.Join(extracted, header.Name)
		if err := os.MkdirAll(filepath.Dir(destination), 0755); err != nil {
			t.Fatal(err)
		}
		content, err := io.ReadAll(tarReader)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(destination, content, 0644); err != nil {
			t.Fatal(err)
		}
	}
	for _, page := range []string{"README.md", "docs/README.md", "docs/reference/README.md", "docs/technical/README.md", "man/uio.1"} {
		pageContent, err := os.ReadFile(filepath.Join(extracted, page))
		if err != nil || len(pageContent) == 0 {
			t.Fatalf("missing archive entry point %s: %v", page, err)
		}
	}
	if err := doccheck.Check(extracted); err != nil {
		t.Fatal(err)
	}
}
