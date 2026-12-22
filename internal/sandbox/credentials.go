package sandbox

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

// CredentialFiles are the names under which people keep keys and passwords in a project. Such a file is hidden from commands only when Git does not track it, because a key in a repository is usually a test fixture. A pattern may start with "*".
var CredentialFiles = []string{"credentials.json", ".netrc", ".pypirc", "id_rsa", "id_ed25519", "*.pem", "*.key", "*.p12", "*.pfx"}

// CredentialName reports whether a file name is one of CredentialFiles, in any case.
func CredentialName(name string) bool {
	name = strings.ToLower(name)
	return slices.ContainsFunc(CredentialFiles, func(pattern string) bool {
		ending, any := strings.CutPrefix(pattern, "*")
		return any && strings.HasSuffix(name, ending) || name == pattern
	})
}

// UntrackedCredentials returns which of the candidates below the roots hold credentials that Git does not track, and the files inside the roots that a candidate links to. It looks only at files whose name is one of CredentialFiles, and starts no Git process when there are none. Every path is absolute, and a file below one of the readable paths is left out.
func UntrackedCredentials(roots, candidates, readable []string) []string {
	// links maps each file to check to the candidates that lead to it.
	links := map[string][]string{}
	var files []string
	for _, path := range candidates {
		if !CredentialName(filepath.Base(path)) {
			continue
		}
		file := path
		if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
			// The contents are at the end of the link. Outside the roots, such as a certificate of the system, the rules for that place decide.
			if file, err = filepath.EvalSymlinks(path); err != nil || !below(roots, file) {
				continue
			}
		}
		if info, err := os.Stat(file); err != nil || !info.Mode().IsRegular() || below(readable, path) || below(readable, file) || publicCertificate(file) {
			continue
		}
		if _, seen := links[file]; !seen {
			files = append(files, file)
		}
		links[file] = append(links[file], path)
	}
	tracked := trackedFiles(files)
	var untracked []string
	for _, file := range files {
		if !tracked[file] {
			untracked = append(append(untracked, file), links[file]...)
		}
	}
	slices.Sort(untracked)
	return slices.Compact(untracked)
}

// below reports whether a path is one of the folders or lies in one.
func below(folders []string, path string) bool {
	return slices.ContainsFunc(folders, func(folder string) bool { return pathWithin(path, folder) })
}

// publicCertificateLimit bounds how much of a file is read to see whether it holds only certificates. The list of every public authority is about 300 KB.
const publicCertificateLimit = 1 << 20

// publicCertificate reports whether a .pem file holds certificates or public keys and no private key. Python environments and test suites bring such files, and hiding them would break every TLS connection of the programs that read them.
func publicCertificate(path string) bool {
	if !strings.EqualFold(filepath.Ext(path), ".pem") {
		return false
	}
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	defer func() { _ = file.Close() }()
	content, err := io.ReadAll(io.LimitReader(file, publicCertificateLimit+1))
	if err != nil || len(content) > publicCertificateLimit || bytes.Contains(content, []byte("PRIVATE")) {
		return false
	}
	return bytes.Contains(content, []byte("-----BEGIN CERTIFICATE-----")) || bytes.Contains(content, []byte("-----BEGIN PUBLIC KEY-----"))
}

// trackedChunk is how many files one Git process checks, which keeps the command line within its limit.
const trackedChunk = 500

// trackedFiles returns the files that Git tracks with their present contents. The contents must match, because a command can write the index: it could otherwise mark a key as tracked and read it in the next run. It cannot name the right contents without reading them first. A tracked file that the user filled in with a real key does not match either.
func trackedFiles(files []string) map[string]bool {
	byRepository := map[string][]string{}
	for _, file := range files {
		for folder := filepath.Dir(file); filepath.Dir(folder) != folder; folder = filepath.Dir(folder) {
			if _, err := os.Lstat(filepath.Join(folder, ".git")); err == nil {
				byRepository[folder] = append(byRepository[folder], file)
				break
			}
		}
	}
	tracked := map[string]bool{}
	for repository, members := range byRepository {
		for chunk := range slices.Chunk(members, trackedChunk) {
			arguments := []string{"--literal-pathspecs", "ls-files", "-s", "-z", "--"}
			for _, file := range chunk {
				arguments = append(arguments, strings.TrimPrefix(file, repository+string(filepath.Separator)))
			}
			for entry := range strings.SplitSeq(listIndex(repository, arguments), "\x00") {
				facts, name, found := strings.Cut(entry, "\t")
				fields := strings.Fields(facts)
				if !found || len(fields) != 3 {
					continue
				}
				if file := filepath.Join(repository, filepath.FromSlash(name)); blobHash(file, len(fields[1])) == fields[1] {
					tracked[file] = true
				}
			}
		}
	}
	return tracked
}

// indexAnswers keeps what Git said about an index, so the sandbox and both snapshots of a run ask only once while the index stays the same. In a large repository each question takes more than 10 milliseconds.
var indexAnswers sync.Map

// listIndex runs a Git command that only reads the index of a repository. Without an answer from Git it returns nothing, so no file counts as tracked and every key stays hidden.
func listIndex(repository string, arguments []string) string {
	key := ""
	var status unix.Stat_t
	// The time of the last status change cannot be set, so a command cannot hide a change of the index. A linked work tree keeps its index elsewhere and is asked every time.
	if err := unix.Stat(filepath.Join(repository, ".git", "index"), &status); err == nil {
		key = fmt.Sprint(status.Ino, status.Size, status.Ctim, repository, "\x00", strings.Join(arguments, "\x00"))
		if answer, found := indexAnswers.Load(key); found {
			return answer.(string)
		}
	}
	output, err := gitCommand(repository, arguments...).Output()
	if err != nil {
		return ""
	}
	if key != "" {
		indexAnswers.Store(key, string(output))
	}
	return string(output)
}

// blobHash is the ID under which Git stores the contents of a file, or empty when it cannot be read. The length of the ID tells which of its two hash functions the repository uses.
func blobHash(path string, length int) string {
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return ""
	}
	digest := sha1.New()
	if length == hex.EncodedLen(sha256.Size) {
		digest = sha256.New()
	}
	_, _ = fmt.Fprintf(digest, "blob %d\x00", info.Size())
	if _, err = io.Copy(digest, file); err != nil {
		return ""
	}
	return hex.EncodeToString(digest.Sum(nil))
}

// credentialRegexes match the credential files that were found, or every file of these names below a root when their paths would not fit on the command line.
func credentialRegexes(policy Policy) []string {
	expressions := groupedRegexes(policy.HiddenRoots, policy.Credentials(), "$", false)
	total := 0
	for _, expression := range expressions {
		total += len(expression)
	}
	if total > nestedLimit {
		return hiddenRegexes(policy.HiddenRoots, CredentialFiles)
	}
	return expressions
}
