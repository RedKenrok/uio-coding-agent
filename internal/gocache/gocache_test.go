package gocache

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newCache makes an empty private and user cache with a clock that stands still at the current time.
func newCache(t *testing.T) cache {
	t.Helper()
	now := time.Now()
	return cache{private: t.TempDir(), user: t.TempDir(), now: func() time.Time { return now }}
}

// identifier is a hash that stands for an action or a result.
func identifier(text string) []byte {
	sum := sha256.Sum256([]byte(text))
	return sum[:]
}

// store puts the result of an action in a cache folder, as if it was last used some time ago.
func store(t *testing.T, folder, action, body string, now time.Time, age time.Duration) string {
	t.Helper()
	writer := cache{private: folder, now: func() time.Time { return now.Add(-age) }}
	path, err := writer.put(request{ActionID: identifier(action), OutputID: identifier(body), BodySize: int64(len(body))}, []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{path, entryPath(folder, identifier(action), "a")} {
		if err := os.Chtimes(file, now.Add(-age), now.Add(-age)); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

// TestServe protects the conversation with the go command: the helper first names its commands, answers every request with its ID, reads a body that follows a request, and stops after a close request.
func TestServe(t *testing.T) {
	cache := newCache(t)
	shared := store(t, cache.user, "shared", "from the user", cache.now(), 0)
	var input, output bytes.Buffer
	messages := json.NewEncoder(&input)
	for _, message := range []any{
		request{ID: 1, Command: "get", ActionID: identifier("new")},
		request{ID: 2, Command: "put", ActionID: identifier("new"), OutputID: identifier("built"), BodySize: 5}, []byte("built"),
		request{ID: 3, Command: "put", ActionID: identifier("empty"), OutputID: identifier("")},
		request{ID: 4, Command: "get", ActionID: identifier("new")},
		request{ID: 5, Command: "get", ActionID: identifier("empty")},
		request{ID: 6, Command: "get", ActionID: identifier("shared")},
		request{ID: 7, Command: "put", ActionID: []byte("short"), OutputID: identifier("")},
		request{ID: 8, Command: "other"},
		request{ID: 9, Command: "close"},
		request{ID: 10, Command: "get", ActionID: identifier("new")},
	} {
		if err := messages.Encode(message); err != nil {
			t.Fatal(err)
		}
	}
	if err := cache.serve(&input, &output); err != nil {
		t.Fatal(err)
	}
	var answers []response
	for decoder := json.NewDecoder(&output); decoder.More(); {
		var answer response
		if err := decoder.Decode(&answer); err != nil {
			t.Fatal(err)
		}
		if answer.ID != int64(len(answers)) {
			t.Fatalf("answer %d has ID %d", len(answers), answer.ID)
		}
		answers = append(answers, answer)
	}
	if len(answers) != 10 || strings.Join(answers[0].KnownCommands, " ") != "get put close" {
		t.Fatalf("answers: %+v", answers)
	}
	if !answers[1].Miss || answers[7].Err == "" || answers[8].Err == "" {
		t.Errorf("a missing result or a wrong request was accepted: %+v", answers)
	}
	for index, want := range map[int]string{4: "built", 5: "", 6: "from the user"} {
		content, err := os.ReadFile(answers[index].DiskPath)
		if err != nil || string(content) != want || answers[index].Size != int64(len(want)) || !bytes.Equal(answers[index].OutputID, identifier(want)) {
			t.Errorf("answer %d is %+v with %q (%v), want %q", index, answers[index], content, err, want)
		}
	}
	if answers[6].DiskPath != shared {
		t.Errorf("a recent result of the user was read from %s", answers[6].DiskPath)
	}
}

// TestIncompleteEntries protects that a damaged or unusual entry counts as missing, so the go command builds the result again instead of failing.
func TestIncompleteEntries(t *testing.T) {
	cache := newCache(t)
	for name, damage := range map[string]func(action, body string) error{
		"cut body":   func(_, body string) error { return os.WriteFile(body, []byte("x"), 0o600) },
		"no body":    func(_, body string) error { return os.Remove(body) },
		"cut action": func(action, _ string) error { return os.WriteFile(action, []byte("v1 00"), 0o600) },
		"other action": func(action, _ string) error {
			return os.Rename(entryPath(cache.user, identifier("other"), "a"), action)
		},
		"program folder": func(_, body string) error { _ = os.Remove(body); return os.Mkdir(body, 0o700) },
	} {
		store(t, cache.user, "other", "other", cache.now(), 0)
		body := store(t, cache.user, name, "result of "+name, cache.now(), 0)
		if err := damage(entryPath(cache.user, identifier(name), "a"), body); err != nil {
			t.Fatal(err)
		}
		if found := cache.get(identifier(name)); !found.Miss {
			t.Errorf("%s: %+v", name, found)
		}
	}
}

// TestOldResultIsCopied protects a build from losing a result halfway: one that the user's own go command may soon remove is copied to the private cache, also over an incomplete file there.
func TestOldResultIsCopied(t *testing.T) {
	cache := newCache(t)
	original := store(t, cache.user, "old", "old result", cache.now(), copyAge)
	found := cache.get(identifier("old"))
	if found.Miss || !strings.HasPrefix(found.DiskPath, cache.private) {
		t.Fatalf("found %+v", found)
	}
	if err := os.Remove(original); err != nil {
		t.Fatal(err)
	}
	if found = cache.get(identifier("old")); found.Miss {
		t.Fatal("the copy was not found")
	}
	if information, err := os.Stat(found.DiskPath); err != nil || cache.now().Sub(information.ModTime()).Abs() > time.Second {
		t.Fatalf("the copy kept the age of the original: %v %v", information.ModTime(), err)
	}
	store(t, cache.user, "cut", "whole result", cache.now(), copyAge)
	cut := entryPath(cache.private, identifier("whole result"), "d")
	if err := writeFile(cut, []byte("who")); err != nil {
		t.Fatal(err)
	}
	if found = cache.get(identifier("cut")); !found.Miss {
		t.Fatalf("an incomplete copy was used: %+v", found)
	}
	store(t, cache.private, "cut", "whole result", cache.now(), 0)
	if found = cache.get(identifier("cut")); found.Miss || found.DiskPath != cut {
		t.Fatalf("a new build did not replace the incomplete copy: %+v", found)
	}
}

// TestTrim protects the size of the private cache: results that nothing used for five days go, at most once a day, while a use in between keeps one. Nothing in the user's cache is removed.
func TestTrim(t *testing.T) {
	cache := newCache(t)
	user := store(t, cache.user, "user", "user", cache.now(), 2*trimAge)
	unused := store(t, cache.private, "unused", "unused", cache.now(), trimAge+time.Minute)
	used := store(t, cache.private, "used", "used", cache.now(), trimAge+time.Minute)
	recent := store(t, cache.private, "recent", "recent", cache.now(), trimAge-time.Minute)
	// The second action shares its result with the first, whose use already marks that result.
	store(t, cache.private, "also used", "used", cache.now(), trimAge+time.Minute)
	for _, action := range []string{"used", "also used"} {
		if cache.get(identifier(action)).Miss {
			t.Fatalf("the result of %q is missing", action)
		}
	}
	if err := os.WriteFile(filepath.Join(cache.private, "trim.txt"), []byte(fmt.Sprint(cache.now().Add(-trimInterval+time.Minute).Unix())), 0o600); err != nil {
		t.Fatal(err)
	}
	cache.trim()
	if _, err := os.Stat(unused); err != nil {
		t.Fatalf("a second check on the same day removed a result: %v", err)
	}
	if err := os.Remove(filepath.Join(cache.private, "trim.txt")); err != nil {
		t.Fatal(err)
	}
	cache.trim()
	if _, err := os.Stat(unused); !os.IsNotExist(err) {
		t.Errorf("an unused result stayed: %v", err)
	}
	for _, path := range []string{user, used, recent, entryPath(cache.private, identifier("used"), "a"), entryPath(cache.private, identifier("also used"), "a"), filepath.Join(cache.private, "trim.txt")} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("trim removed a file that must stay: %v", err)
		}
	}
}
