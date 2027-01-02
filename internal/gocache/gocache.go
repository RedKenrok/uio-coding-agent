// Package gocache is the build cache helper that the go command of a sandboxed command talks to. Each project has a private Go build cache, and without the helper every project would build and store the standard library and its dependencies again. The helper looks in the private cache first and then in the user's own cache, which commands can read but not change. It stores new results only in the private cache.
//
// The go command starts the program in GOCACHEPROG and sends it one JSON request at a time over standard input. Go 1.24 and later do this. An earlier go command ignores the variable and uses the private cache alone. Both folders have the layout of Go's own disk cache, so a go command with and without the helper can use the same private cache.
package gocache

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Command is the hidden uio command that runs the helper, followed by the user's cache folder.
const Command = "__gocache"

// testLogStart is the first line of the list that isTestLog recognises, from testlogMagic in the go command.
const testLogStart = "# test log\n"

// The ages that Go's own cache uses. Go removes a result that nothing used for five days, looks for such results once a day, and records a use only when the last record is an hour old.
const (
	usedInterval = time.Hour
	trimInterval = 24 * time.Hour
	trimAge      = 5*24*time.Hour + usedInterval
	// A result in the user's cache that the user's own go command may remove before its next daily check is copied first, because a file must stay until the build ends.
	copyAge = trimAge - trimInterval
)

// request is one message of the go command. ActionID names what was built, and OutputID is the SHA-256 hash of the result.
type request struct {
	ID       int64
	Command  string
	ActionID []byte
	OutputID []byte
	BodySize int64
}

// response is the answer to the request with the same ID. The first response has ID 0 and lists the commands that the helper knows.
type response struct {
	ID            int64
	Err           string     `json:",omitempty"`
	KnownCommands []string   `json:",omitempty"`
	Miss          bool       `json:",omitempty"`
	OutputID      []byte     `json:",omitempty"`
	Size          int64      `json:",omitempty"`
	Time          *time.Time `json:",omitempty"`
	DiskPath      string     `json:",omitempty"`
}

// cache is the private cache of the project, which the helper writes, and the cache of the user, which it only reads.
type cache struct {
	private, user string
	now           func() time.Time
}

// Main runs the helper until the go command closes it, and returns the exit code. The one argument is the user's cache folder. The private cache is the folder in GOCACHE, which the go command always sets for the programs it starts.
func Main(arguments []string, input io.Reader, output, diagnostics io.Writer) int {
	private := os.Getenv("GOCACHE")
	if len(arguments) != 1 || !filepath.IsAbs(private) {
		_, _ = fmt.Fprintln(diagnostics, "uio "+Command+" is started by the go command")
		return 2
	}
	if err := (cache{private: private, user: arguments[0], now: time.Now}).serve(input, output); err != nil {
		_, _ = fmt.Fprintln(diagnostics, "uio "+Command+":", err)
		return 1
	}
	return 0
}

// serve answers requests in the order in which they arrive, until a close request or the end of the input.
func (cache cache) serve(input io.Reader, output io.Writer) error {
	requests, responses := json.NewDecoder(bufio.NewReader(input)), json.NewEncoder(output)
	if err := responses.Encode(response{KnownCommands: []string{"get", "put", "close"}}); err != nil {
		return err
	}
	for {
		var received request
		if err := requests.Decode(&received); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
		var answer response
		switch received.Command {
		case "get":
			answer = cache.get(received.ActionID)
		case "put":
			// The body follows as a value of its own, and only when it is not empty.
			var body []byte
			if received.BodySize > 0 {
				if err := requests.Decode(&body); err != nil {
					return err
				}
			}
			path, err := cache.put(received, body)
			if err != nil {
				answer.Err = err.Error()
			}
			answer.DiskPath = path
		case "close":
			cache.trim()
			return responses.Encode(response{ID: received.ID})
		default:
			answer.Err = "unknown command " + strconv.Quote(received.Command)
		}
		answer.ID = received.ID
		if err := responses.Encode(answer); err != nil {
			return err
		}
	}
}

// get finds the result of an action, first in the private cache and then in the user's. It marks a private entry as used.
func (cache cache) get(action []byte) response {
	if found, used, ok := find(cache.private, action); ok {
		// Several actions can share one result, so the age of the result says nothing about the action.
		action := entryPath(cache.private, action, "a")
		if information, err := os.Stat(action); err == nil && cache.now().Sub(information.ModTime()) >= usedInterval {
			cache.markUsed(action)
		}
		if cache.now().Sub(used) >= usedInterval {
			cache.markUsed(found.DiskPath)
		}
		return found
	}
	found, used, ok := find(cache.user, action)
	// A test that passed outside the sandbox can fail inside it, so a command does not get the user's test results.
	ok = ok && !isTestLog(found)
	if ok && cache.now().Sub(used) >= copyAge {
		found, ok = cache.adopt(action, found)
	}
	if !ok {
		return response{Miss: true}
	}
	return found
}

// adopt copies a result of the user's cache to the private cache. The copy shares its blocks with the original, so it takes almost no space. A failure only means that the go command builds the result again.
func (cache cache) adopt(action []byte, found response) (response, bool) {
	path := entryPath(cache.private, found.OutputID, "d")
	if os.MkdirAll(filepath.Dir(path), 0o700) != nil {
		return response{}, false
	}
	if err := unix.Clonefile(found.DiskPath, path, unix.CLONE_NOFOLLOW); err != nil && !errors.Is(err, fs.ErrExist) {
		return response{}, false
	}
	// The copy has the age of the original, and an existing file can be one that an interrupted go command left incomplete.
	cache.markUsed(path)
	if information, err := os.Stat(path); err != nil || information.Size() != found.Size {
		return response{}, false
	}
	if cache.writeAction(action, found.OutputID, found.Size, *found.Time) != nil {
		return response{}, false
	}
	found.DiskPath = path
	return found, true
}

// put stores a result in the private cache and returns the path of its file.
func (cache cache) put(received request, body []byte) (string, error) {
	if len(received.ActionID) != sha256.Size || len(received.OutputID) != sha256.Size {
		return "", errors.New("a put request needs an action and an output of 32 bytes")
	}
	if int64(len(body)) != received.BodySize {
		return "", fmt.Errorf("the body has %d bytes instead of %d", len(body), received.BodySize)
	}
	path := entryPath(cache.private, received.OutputID, "d")
	// Different actions often give the same result, which is then written once.
	if existing, err := os.ReadFile(path); err == nil && bytes.Equal(existing, body) {
		cache.markUsed(path)
	} else if err := writeFile(path, body); err != nil {
		return "", err
	}
	return path, cache.writeAction(received.ActionID, received.OutputID, received.BodySize, cache.now())
}

// writeAction records which result an action gave, in the format of Go's own cache.
func (cache cache) writeAction(action, output []byte, size int64, built time.Time) error {
	return writeFile(entryPath(cache.private, action, "a"), fmt.Appendf(nil, "v1 %x %x %20d %20d\n", action, output, size, built.UnixNano()))
}

// markUsed records that a file of the private cache was used now, so it is not removed as unused. A failure costs at most a new build later.
func (cache cache) markUsed(path string) {
	now := cache.now()
	_ = os.Chtimes(path, now, now)
}

// trim removes the results of the private cache that nothing used for five days, at most once a day. The go command leaves this to the helper. The time of the last check is in the file that Go's own cache uses for it.
func (cache cache) trim() {
	now, record := cache.now(), filepath.Join(cache.private, "trim.txt")
	if content, err := os.ReadFile(record); err == nil {
		if seconds, err := strconv.ParseInt(strings.TrimSpace(string(content)), 10, 64); err == nil {
			if age := now.Sub(time.Unix(seconds, 0)); age < trimInterval && age > -usedInterval {
				return
			}
		}
	}
	if writeFile(record, strconv.AppendInt(nil, now.Unix(), 10)) != nil {
		return
	}
	for index := range 256 {
		folder := filepath.Join(cache.private, fmt.Sprintf("%02x", index))
		entries, _ := os.ReadDir(folder)
		for _, entry := range entries {
			if !strings.HasSuffix(entry.Name(), "-a") && !strings.HasSuffix(entry.Name(), "-d") {
				continue
			}
			if information, err := entry.Info(); err == nil && now.Sub(information.ModTime()) > trimAge {
				// Go keeps a built program as a folder that holds the file.
				_ = os.RemoveAll(filepath.Join(folder, entry.Name()))
			}
		}
	}
}

// isTestLog reports whether a result is the list of files and variables that a passed test used. The go command reads that list before it reuses the output of the test, so a test without it runs again. A result that cannot be read counts as one, because the go command could not use it either.
func isTestLog(found response) bool {
	if found.Size < int64(len(testLogStart)) {
		return false
	}
	file, err := os.Open(found.DiskPath)
	if err != nil {
		return true
	}
	defer func() { _ = file.Close() }()
	start := make([]byte, len(testLogStart))
	_, err = io.ReadFull(file, start)
	return err != nil || string(start) == testLogStart
}

// find reads the result of an action from one cache folder, with the time of the last recorded use of the result. Anything that is not a complete entry counts as missing, also a program that Go keeps as a folder, because the helper's protocol has no place for its name.
func find(folder string, action []byte) (response, time.Time, bool) {
	missing := func() (response, time.Time, bool) { return response{}, time.Time{}, false }
	if len(action) != sha256.Size {
		return missing()
	}
	content, err := os.ReadFile(entryPath(folder, action, "a"))
	if err != nil {
		return missing()
	}
	fields := strings.Fields(string(content))
	if len(fields) != 5 || fields[0] != "v1" || fields[1] != hex.EncodeToString(action) {
		return missing()
	}
	output, outputErr := hex.DecodeString(fields[2])
	size, sizeErr := strconv.ParseInt(fields[3], 10, 64)
	nanoseconds, timeErr := strconv.ParseInt(fields[4], 10, 64)
	if errors.Join(outputErr, sizeErr, timeErr) != nil || len(output) != sha256.Size {
		return missing()
	}
	path := entryPath(folder, output, "d")
	information, err := os.Stat(path)
	if err != nil || !information.Mode().IsRegular() || information.Size() != size {
		return missing()
	}
	built := time.Unix(0, nanoseconds)
	return response{OutputID: output, Size: size, Time: &built, DiskPath: path}, information.ModTime(), true
}

// entryPath is the file of an action ("a") or a result ("d") in a cache folder. The first byte of the name selects one of 256 folders.
func entryPath(folder string, identifier []byte, kind string) string {
	name := hex.EncodeToString(identifier)
	return filepath.Join(folder, name[:2], name+"-"+kind)
}

// writeFile puts a whole file in place at once, because other go commands of the project can read the cache at the same time. The temporary name ends like a result, so that trim removes one that an interrupted helper left behind.
func writeFile(path string, content []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(filepath.Dir(path), "uio-*-d")
	if err != nil {
		return err
	}
	_, err = temporary.Write(content)
	if err = errors.Join(err, temporary.Close()); err == nil {
		err = os.Rename(temporary.Name(), path)
	}
	if err != nil {
		_ = os.Remove(temporary.Name())
	}
	return err
}
