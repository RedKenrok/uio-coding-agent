// Command release assembles reviewable artifacts without publishing or handling signing credentials.
package main

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/doccheck"
)

// main reads the release flags and exits non-zero when the artifacts cannot be assembled.
func main() {
	version := flag.String("version", "dev", "artifact version")
	base := flag.String("base-url", "", "HTTPS directory containing published archives")
	dist := flag.String("dist", "dist", "binary and archive directory")
	flag.Parse()
	if err := run(*version, *base, *dist); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// target names the only platform uio is released for, as it appears in the names of the binary and the archive.
const target = "darwin-arm64"

// run packages the binary in the distribution directory into a reviewable archive with a checksum file, and writes a Homebrew formula when a base URL is given.
func run(version, base, dist string) error {
	if !regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.+_-]*$`).MatchString(version) {
		return errors.New("invalid release version")
	}
	if base != "" {
		baseURL, err := url.Parse(base)
		if err != nil || baseURL.Scheme != "https" || baseURL.Host == "" || baseURL.User != nil || baseURL.RawQuery != "" || baseURL.Fragment != "" {
			return errors.New("release base URL must be HTTPS without credentials, query or fragment")
		}
	}
	name := "uio-" + version + "-" + target + ".tar.gz"
	if err := archive(filepath.Join(dist, name), filepath.Join(dist, "uio-"+target)); err != nil {
		return err
	}
	archiveFile, err := os.Open(filepath.Join(dist, name))
	if err != nil {
		return err
	}
	hasher := sha256.New()
	_, err = io.Copy(hasher, archiveFile)
	closeErr := archiveFile.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	hash := fmt.Sprintf("%x", hasher.Sum(nil))
	sums := fmt.Sprintf("%s  %s\n", hash, name)
	if err := os.WriteFile(filepath.Join(dist, "SHA256SUMS"), []byte(sums), 0644); err != nil {
		return err
	}
	if base == "" {
		return nil
	}
	return os.WriteFile(filepath.Join(dist, "uio.rb"), []byte(formula(version, strings.TrimRight(base, "/"), hash)), 0644)
}

// archiveInput is one file to store in a release archive: where it is read from and the path it gets inside the archive.
type archiveInput struct {
	source string
	name   string
}

// archive writes a gzip compressed tar file at path holding the binary, the licenses, the completions and every documentation page with its linked assets. The licenses of the linked libraries ask for their text to ship with the binary, so THIRD_PARTY_NOTICES is part of every archive. The archive is assembled in a temporary file and renamed into place, so a failure never leaves a half written archive behind.
func archive(path, binary string) (err error) {
	inputs := []archiveInput{{binary, "uio"}, {"README.md", "README.md"}, {"LICENSE", "LICENSE"}, {"THIRD_PARTY_NOTICES", "THIRD_PARTY_NOTICES"}, {"man/uio.1", "man/uio.1"}, {"completions/uio.bash", "completions/uio.bash"}, {"completions/_uio", "completions/_uio"}, {"completions/uio.fish", "completions/uio.fish"}}
	// Contributor pages cite measurement evidence, so keep all docs and their linked assets.
	seeds := []string{"README.md"}
	err = filepath.WalkDir("docs", func(visitedPath string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !entry.IsDir() && filepath.Ext(visitedPath) == ".md" {
			seeds = append(seeds, visitedPath)
		}
		return nil
	})
	if err != nil {
		return err
	}
	pages, err := doccheck.Files(".", seeds)
	if err != nil {
		return err
	}
	// Documentation links to README.md and the licenses, which are already inputs, and a tar file with the same name twice makes extraction overwrite one copy with the other.
	archived := map[string]bool{}
	for _, input := range inputs {
		archived[input.name] = true
	}
	for _, page := range pages {
		name := filepath.ToSlash(page)
		if archived[name] {
			continue
		}
		archived[name] = true
		inputs = append(inputs, archiveInput{page, name})
	}
	// Validate every input before replacing a previously assembled archive.
	for _, input := range inputs {
		info, statErr := os.Stat(input.source)
		if statErr != nil {
			return statErr
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("not a regular release input: %s", input.source)
		}
	}
	temporaryFile, err := os.CreateTemp(filepath.Dir(path), ".archive-*")
	if err != nil {
		return err
	}
	defer func() {
		// The result of the operation is already determined, so closing this handle is cleanup only.
		_ = temporaryFile.Close()
		// The file is temporary and may already have been renamed on success.
		_ = os.Remove(temporaryFile.Name())
	}()
	gzipWriter := gzip.NewWriter(temporaryFile)
	tarWriter := tar.NewWriter(gzipWriter)
	for _, input := range inputs {
		content, readErr := os.ReadFile(input.source)
		if readErr != nil {
			return readErr
		}
		mode := int64(0644)
		if input.name == "uio" {
			mode = 0755
		}
		// Fixed metadata makes checksums stable when the same binaries are packaged again.
		if readErr = tarWriter.WriteHeader(&tar.Header{Name: input.name, Mode: mode, Size: int64(len(content)), ModTime: time.Unix(0, 0)}); readErr != nil {
			return readErr
		}
		if _, readErr = tarWriter.Write(content); readErr != nil {
			return readErr
		}
	}
	if err = tarWriter.Close(); err != nil {
		return err
	}
	if err = gzipWriter.Close(); err != nil {
		return err
	}
	if err = temporaryFile.Close(); err != nil {
		return err
	}
	return os.Rename(temporaryFile.Name(), path)
}

// formula renders the Homebrew formula that installs the published archive, using the checksum of the archive just built so the formula can never point at a different file than the one uploaded. It has no version line, because Homebrew reads the version from the URL and its audit rejects a line that repeats it.
func formula(version, base string, hash string) string {
	homepage := strings.Split(base, "/releases/download/")[0]
	return fmt.Sprintf(`class Uio < Formula
  desc "Coding agent CLI with durable shell conversations"
  homepage %q
  url %q
  sha256 %q

  depends_on arch: :arm64
  depends_on macos: :tahoe

  def install
    bin.install "uio"
    man1.install "man/uio.1"
    bash_completion.install "completions/uio.bash" => "uio"
    zsh_completion.install "completions/_uio"
    fish_completion.install "completions/uio.fish"
    doc.install "README.md", "docs"
    prefix.install "LICENSE", "THIRD_PARTY_NOTICES"
  end

  test do
    assert_match "uio", shell_output("#{bin}/uio --version")
    ENV["UIO_DATA_DIR"] = testpath/"data"
    ENV["XDG_CONFIG_HOME"] = testpath/"config"
    ENV["UIO_SHELL_KEY"] = "homebrew-test"
    assert_match "hello", shell_output("#{bin}/uio --model fake/echo --tools=off hello")
  end
end
`, homepage, base+"/uio-"+version+"-"+target+".tar.gz", hash)
}
