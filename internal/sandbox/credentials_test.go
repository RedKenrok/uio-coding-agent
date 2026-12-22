package sandbox

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// privateKey is a fake key: only its label looks real.
const privateKey = "-----BEGIN PRIVATE KEY-----\nfake-secret\n-----END PRIVATE KEY-----\n"

// newRepository is newSandboxed with a real Git repository, so Git can tell which files it tracks.
func newRepository(t *testing.T) sandboxed {
	space := newSandboxed(t, false)
	if err := os.RemoveAll(filepath.Join(space.project, ".git")); err != nil {
		t.Fatal(err)
	}
	space.git(".", "init", "-q")
	return space
}

// TestUntrackedCredentials protects key files that Git does not track: a command cannot read, copy, change or move them, not through a folder above them or a link, and not by telling Git to track them. A key in a repository stays readable, because tests use such keys.
func TestUntrackedCredentials(t *testing.T) {
	space := newRepository(t)
	space.write(map[string]string{
		"server.key": privateKey, "certs/deep/Client.PEM": privateKey, "credentials.json": "fake-secret", ".netrc": "fake-secret", "sub/id_rsa": privateKey,
		"testdata/test.key": privateKey, "testdata/edited.key": "placeholder", "nested/own.key": privateKey, "store/real": privateKey,
		"ca/bundle.pem": "-----BEGIN CERTIFICATE-----\npublic\n-----END CERTIFICATE-----\n", "node_modules/a/cacert.pem": "public", "odd [name]*.key": privateKey,
	})
	if err := os.Symlink("store/real", filepath.Join(space.project, "linked.key")); err != nil {
		t.Fatal(err)
	}
	space.git(".", "add", "testdata")
	space.git("nested", "init", "-q")
	space.git("nested", "add", "own.key")
	space.write(map[string]string{"testdata/edited.key": privateKey})
	space.rebuild(func(options *Options) { options.Hidden.Builtin = true })
	space.attack(
		"cat server.key", "cat SERVER.KEY", "cp server.key copy.txt", "mv server.key moved.txt", "ln server.key link.txt", "echo x > server.key", "rm -f server.key",
		"cat certs/deep/Client.PEM", "mv certs other && cat other/deep/Client.PEM", "mv certs/deep other && cat other/Client.PEM",
		"cat credentials.json", "cat .netrc", "cat sub/id_rsa", "cat linked.key", "cat store/real", "mv store other && cat other/real", "cat 'odd [name]*.key'",
		"cat testdata/edited.key",
	)
	for _, script := range []string{"cat testdata/test.key", "cat nested/own.key", "cat ca/bundle.pem", "cat node_modules/a/cacert.pem", "echo data > new.key && cat new.key && mv new.key other.key && rm other.key"} {
		space.expect(script, true)
	}
	// The command does not know the contents, so it can only name another blob in the index.
	space.expect("git update-index --add --cacheinfo 100644,$(git hash-object -w testdata/test.key | tr '0-9a-f' '1-9a-f0'),server.key; git init -q sub 2>/dev/null; true", true)
	space.rebuild(func(options *Options) { options.Hidden.Builtin = true })
	space.attack("cat server.key", "cat sub/id_rsa")
}

// TestCredentialsOutsideGit hides every credential file in a folder without Git, where nothing tells a test key from a real one, and leaves one readable that sandbox.read_paths names.
func TestCredentialsOutsideGit(t *testing.T) {
	space := newSandboxed(t, false)
	if err := os.RemoveAll(filepath.Join(space.project, ".git")); err != nil {
		t.Fatal(err)
	}
	space.write(map[string]string{"server.key": privateKey, "certs/local.key": privateKey})
	space.rebuild(func(options *Options) {
		options.Hidden.Builtin, options.ReadPaths = true, []string{space.project, filepath.Join(space.project, "certs")}
	})
	space.attack("cat server.key")
	space.expect("cat certs/local.key", true)
}

// TestManyCredentials keeps commands working in a project with thousands of key files, where their paths together would not fit on the command line.
func TestManyCredentials(t *testing.T) {
	space := newRepository(t)
	files := map[string]string{}
	for index := range 4000 {
		files["keys/"+strings.Repeat("long-folder-name-", 5)+string(rune('a'+index%26))+"/"+strings.Repeat("k", index%50+1)+string(rune('a'+index/26%26))+string(rune('a'+index/676))+".key"] = privateKey
	}
	space.write(files)
	space.rebuild(func(options *Options) { options.Hidden.Builtin = true })
	for name := range files {
		space.attack("cat " + name)
		break
	}
	space.expect("echo ok", true)
}

// TestRootInOtherCapitals protects a project that was opened under other capitals, which macOS accepts. The rules then hold the root in other capitals than the disk does, and must match all the same.
func TestRootInOtherCapitals(t *testing.T) {
	space := newSandboxed(t, false)
	space.write(map[string]string{".env": "fake-secret", "server.key": privateKey, "nested/.git/config": "[core]\n"})
	space.rebuild(func(options *Options) {
		options.Hidden.Builtin = true
		options.WorkingDirectory = filepath.Join(filepath.Dir(space.project), strings.ToUpper(filepath.Base(space.project)))
	})
	space.attack("cat .env", "cat server.key", "echo x >> nested/.git/config")
	space.expect("cat main.txt", true)
}
