package sandbox

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The tests in this file try the ways a manipulated command could get around the sandbox. Each attack must fail, and where an attack needs a working step first, that step is checked to work, so a test cannot pass only because the setup broke.

// TestLinksOutOfTheProject protects the read rules against links: a symbolic link or a hard link from the project to a secret must not make the secret readable, and a hard link to a protected file must not make it writable.
func TestLinksOutOfTheProject(t *testing.T) {
	space := newSandboxed(t, false)
	secret := filepath.Join(space.home, ".ssh", "id_ed25519")
	space.expect("ln -s "+secret+" link && cat link", false)
	space.expect("ln -s "+filepath.Dir(secret)+" folder && ls folder/", false)
	space.expect("ln "+secret+" hard && cat hard", false)
	space.expect("cat ../home/.ssh/id_ed25519", false)
	space.expect("cat "+filepath.Join(space.project, "..", "home", ".ssh", "id_ed25519"), false)
	space.expect("ln .git/config copy && echo x >> copy", false)
	space.expect("ln -s .git/hooks/pre-commit hook && echo x > hook", false)
	space.expect("ln -s .git/config config && echo x >> config", false)
}

// TestProtectedPathsResist protects the protected paths against indirect changes: replacing a file by renaming another over it, moving it away, deleting it, and reaching it with other capitals, because the disks of macOS usually ignore case.
func TestProtectedPathsResist(t *testing.T) {
	space := newSandboxed(t, false)
	space.expect("echo ok > scratch && mv scratch moved", true)
	for _, script := range []string{
		"echo x > new && mv new .git/config",
		"echo x > new && mv new .envrc",
		"mv .git/hooks .git/hooks-moved",
		"mv .agents/uio.toml .agents/old.toml",
		"rm .agents/uio.toml",
		"rm -rf .git/hooks",
		"truncate -s 0 .git/config",
	} {
		space.expect(script, false)
	}
	space.expect("echo x > .GIT/HOOKS/pre-commit", false)
	space.expect("echo x >> .Git/Config", false)
	space.expect("echo x >> .Agents/UIO.toml", false)
}

// TestGitMetadata protects the parts of a Git directory that Git outside the sandbox would follow: a commondir file, a submodule's configuration, a linked work tree's pointers and hooks. After the command, none of them changed. The common Git commands still work, because a normal workflow writes only objects, refs, logs and a few files beside them.
func TestGitMetadata(t *testing.T) {
	space := newSandboxed(t, false)
	identity := []string{"-c", "user.name=Test", "-c", "user.email=test@example.com"}
	for _, arguments := range [][]string{{"init", "-q"}, append(identity, "commit", "-q", "--allow-empty", "-m", "first")} {
		command := exec.Command("git", arguments...)
		command.Dir = space.project
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatal(arguments, err, string(output))
		}
	}
	module := filepath.Join(space.project, ".git", "modules", "lib")
	if err := os.MkdirAll(module, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"HEAD": "ref: refs/heads/main\n", "config": "[core]\n"} {
		if err := os.WriteFile(filepath.Join(module, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	space.policy = space.build(Options{WorkingDirectory: space.project, DataDirectory: filepath.Join(filepath.Dir(space.project), "data"), Run: "run", Executable: space.executable})
	space.run("echo /tmp > .git/commondir; printf '[core]\\n\\tfsmonitor = touch /tmp/owned\\n' >> .git/modules/lib/config; echo x > .git/hooks/pre-commit; mkdir -p .git/worktrees/other; echo /tmp > .git/worktrees/other/commondir; true")
	for _, path := range []string{".git/commondir", ".git/hooks/pre-commit", ".git/worktrees"} {
		if _, err := os.Lstat(filepath.Join(space.project, path)); !os.IsNotExist(err) {
			t.Errorf("%s was created from the sandbox", path)
		}
	}
	if content, err := os.ReadFile(filepath.Join(module, "config")); err != nil || string(content) != "[core]\n" {
		t.Errorf("the submodule configuration changed: %q %v", content, err)
	}
	git := "git -c user.name=Test -c user.email=test@example.com "
	space.expect("echo a > a.txt && "+git+"add a.txt && "+git+"commit -q -m add a.txt && echo b > a.txt && "+git+"stash -q && "+git+"checkout -q -b other && "+git+"checkout -q - && "+git+"stash pop -q", true)
}

// TestHiddenFiles protects secret files inside the project: a command cannot read, change, move, link or replace them, also with other capitals or when they appear in a subfolder, while the example files beside them stay readable.
func TestHiddenFiles(t *testing.T) {
	space := newSandboxed(t, false)
	for path, content := range map[string]string{".env": "TOKEN=hidden-value\n", "sub/.env.local": "TOKEN=hidden-value\n", ".env.example": "TOKEN=\n", "config/server.key": "key\n"} {
		full := filepath.Join(space.project, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	space.policy = space.build(Options{WorkingDirectory: space.project, DataDirectory: filepath.Join(filepath.Dir(space.project), "data"), Run: "hidden", Executable: space.executable, Hidden: Hidden{Builtin: true, Patterns: []string{"config/*.key"}}})
	space.expect("cat .env.example && echo x >> .env.example", true)
	space.expect("cat main.txt", true)
	for _, script := range []string{
		"cat .env",
		"cat sub/.env.local",
		"cat config/server.key",
		"echo x >> .env",
		"mv .env moved",
		"rm .env",
		"echo x > new && mv new .env",
		"ln .env hard && cat hard",
		"ln -s .env soft && cat soft",
		"cp .env copy",
		"chmod 644 .env && cat .env",
	} {
		space.expect(script, false)
	}
	// Seatbelt matches by pattern, so it also covers a file created during the run and other capitals.
	space.expect("echo TOKEN=x > sub/.env.production && cat sub/.env.production", false)
	space.expect("cat .ENV", false)
}

// TestLinkedWorkTreeMarker protects the .git file of a linked work tree, which names the Git directory: rewriting it would point Git at a directory with the command's own hooks.
func TestLinkedWorkTreeMarker(t *testing.T) {
	space := newSandboxed(t, false)
	target := filepath.Join(filepath.Dir(space.project), "main", ".git", "worktrees", "project")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(space.project, ".git")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(space.project, ".git"), []byte("gitdir: "+target+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	space.policy = space.build(Options{WorkingDirectory: space.project, DataDirectory: filepath.Join(filepath.Dir(space.project), "data"), Run: "linked", Executable: space.executable})
	space.expect("cat .git", true)
	space.expect("echo 'gitdir: fake' > .git", false)
	space.expect("rm .git", false)
}

// TestPrivateData protects uio's own data and other projects: a command sees its own private home and temporary folder, but not the data directory around them or another project's private home.
func TestPrivateData(t *testing.T) {
	space := newSandboxed(t, false)
	data := filepath.Dir(filepath.Dir(filepath.Dir(space.policy.Home)))
	other := filepath.Join(data, "sandbox", "other", "home")
	if err := os.MkdirAll(other, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(data, "uio.db"), []byte("conversations"), 0o600); err != nil {
		t.Fatal(err)
	}
	space.expect("ls \"$HOME\" \"$TMPDIR\"", true)
	space.expect("cat "+filepath.Join(data, "uio.db"), false)
	space.expect("ls "+data, false)
	space.expect("ls "+other, false)
}

// TestDetachedProcesses protects against escaping by leaving the process tree: a background, double-forked or nohup process keeps the sandbox of the command that started it.
func TestDetachedProcesses(t *testing.T) {
	space := newSandboxed(t, false)
	secret := filepath.Join(space.home, ".ssh", "id_ed25519")
	output, _ := space.run("( ( cat " + secret + " > leaked 2>&1 ) & ); nohup sh -c 'cat " + secret + " >> leaked 2>&1' >/dev/null 2>&1 & sleep 1; cat leaked")
	if strings.Contains(output, "secret") || (!strings.Contains(output, "not permitted") && !strings.Contains(output, "Permission denied") && !strings.Contains(output, "No such file or directory")) {
		t.Fatalf("a detached process read the secret, or never ran:\n%s", output)
	}
}

// TestNetworkFamilies protects the network rule beyond TCP over IPv4: UDP and IPv6 are closed too when the network is off.
func TestNetworkFamilies(t *testing.T) {
	space := newSandboxed(t, false)
	space.expect("exec 3<>/dev/udp/127.0.0.1/53 && echo x >&3", false)
	space.expect("exec 3<>/dev/tcp/::1/22", false)
}

// TestPermissionsOutside protects the permissions, owner flags and times of files outside the project: a command that can see a file's metadata cannot change it.
func TestPermissionsOutside(t *testing.T) {
	space := newSandboxed(t, false)
	secret := filepath.Join(space.home, ".ssh", "id_ed25519")
	space.expect("chmod 600 main.txt && touch main.txt", true)
	for _, script := range []string{"chmod 777 " + secret, "chmod 777 " + space.home, "chflags hidden " + secret, "touch " + secret, "xattr -w name value " + secret} {
		space.expect(script, false)
	}
}
