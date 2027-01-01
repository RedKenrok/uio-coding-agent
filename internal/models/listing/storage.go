package listing

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// storedFile is the JSON of one cache file: the validated generation with the name of the validation its writer applied, so a reader knows whether it may skip that validation.
type storedFile struct {
	Generation
	// Key names the validation the writer applied to every record; see Catalog.Key.
	Key string `json:"validation_key"`
}

// Path names the cache file of one source. The name holds a digest of the source, so two endpoints of one provider never share a file.
func Path(folder string, source Source) string {
	return filepath.Join(folder, "provider-models-"+source.Identity()+".json")
}

// Catalog is one stored generation, read and validated in full, with its records indexed by identity so resolving a model does not scan the list.
type Catalog struct {
	Generation
	// Key is the caller's name for the validation every record passed before Write. A reader that applies the same validation can skip it for records it never resolves.
	Key       string
	positions map[string]int
}

// Lookup returns the record of one model identity. A missing identity is not an error.
func (catalog *Catalog) Lookup(id string) (Model, bool) {
	position, ok := catalog.positions[id]
	if !ok {
		return Model{}, false
	}
	return catalog.Models[position], true
}

// SuppliesEfforts reports whether any record supplies a nonempty effort list, the one field whose validity depends on the reader's local provider settings.
func (catalog *Catalog) SuppliesEfforts() bool {
	for _, model := range catalog.Models {
		var levels []string
		if json.Unmarshal(model.Fields["efforts"], &levels) == nil && len(levels) > 0 {
			return true
		}
	}
	return false
}

// privateOpen opens a cache file without following a final symlink or blocking on a FIFO, and refuses anything other users could have written or read.
func privateOpen(path string) (*os.File, int64, error) {
	descriptor, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, 0, err
	}
	file := os.NewFile(uintptr(descriptor), path)
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, 0, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		_ = file.Close()
		return nil, 0, errors.New("model cache must be a private regular file")
	}
	return file, info.Size(), nil
}

// errDamaged marks a cache file whose content is wrong, as opposed to a path that is not a private regular file, so a refresh knows which files it may replace.
var errDamaged = errors.New("damaged model cache")

// safeCacheDirectory reports whether info is a directory owned by the current user or root and not writable by group or others (allowing root-owned sticky system temp directories).
func safeCacheDirectory(info os.FileInfo, euid uint32) bool {
	if !info.IsDir() {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || (stat.Uid != euid && stat.Uid != 0) {
		return false
	}
	if info.Mode().Perm()&0o022 != 0 {
		return stat.Uid == 0 && info.Mode()&os.ModeSticky != 0
	}
	return true
}

// resolveCacheFolder accepts a symlinked model cache folder (such as a Stow-managed ~/.config/uio) when the link, its parent folder and every folder on the resolved path belong to the user or root and are not writable by group or others.
func resolveCacheFolder(folder string) (string, error) {
	info, err := os.Lstat(folder)
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink == 0 {
		if !info.IsDir() {
			return "", fmt.Errorf("model cache folder %s must be a directory", folder)
		}
		return folder, nil
	}
	euid := uint32(os.Geteuid())
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || (stat.Uid != euid && stat.Uid != 0) {
		return "", fmt.Errorf("model cache folder %s must belong to you or root", folder)
	}
	parent := filepath.Dir(folder)
	parentInfo, err := os.Lstat(parent)
	if err != nil {
		return "", err
	}
	if parentInfo.Mode()&os.ModeSymlink == 0 && !safeCacheDirectory(parentInfo, euid) {
		return "", fmt.Errorf("model cache folder %s sits in an unsafe folder %s", folder, parent)
	}
	resolved, err := filepath.EvalSymlinks(folder)
	if err != nil {
		return "", fmt.Errorf("model cache folder %s cannot be resolved: %w", folder, err)
	}
	for current := resolved; ; current = filepath.Dir(current) {
		currentInfo, statErr := os.Lstat(current)
		if statErr != nil {
			return "", statErr
		}
		if !safeCacheDirectory(currentInfo, euid) {
			return "", fmt.Errorf("model cache folder %s resolves through unsafe folder %s", folder, current)
		}
		if current == filepath.Dir(current) {
			break
		}
	}
	return resolved, nil
}

// Read returns the cached generation of a source, or nil when there is none. It never creates or repairs storage, because prompt preparation runs offline and read-only. A missing folder or file is no cache and returns nil without an error.
func Read(folder string, source Source) (*Catalog, error) {
	resolved, err := resolveCacheFolder(folder)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	file, size, err := privateOpen(Path(resolved, source))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	if size > MaxBytes {
		return nil, fmt.Errorf("%w: exceeds byte limit", errDamaged)
	}
	raw, err := io.ReadAll(io.LimitReader(file, MaxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > MaxBytes {
		return nil, fmt.Errorf("%w: exceeds byte limit", errDamaged)
	}
	var stored storedFile
	if err := decodeStrict(raw, &stored); err != nil {
		return nil, fmt.Errorf("%w: not a valid cache file", errDamaged)
	}
	if stored.Source != source {
		return nil, fmt.Errorf("%w: source mismatch", errDamaged)
	}
	if err := stored.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %w", errDamaged, err)
	}
	positions := make(map[string]int, len(stored.Models))
	for position, model := range stored.Models {
		positions[model.ID] = position
	}
	return &Catalog{Generation: stored.Generation, Key: stored.Key, positions: positions}, nil
}

// decodeStrict refuses anything a lenient decoder would quietly resolve (duplicate keys, unknown fields, trailing data, excessive nesting), so a hand-edited or damaged file is refused instead of being read differently from how it was written.
func decodeStrict(raw []byte, target any) error {
	if err := validateJSON(raw); err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return errors.New("trailing data")
	}
	return nil
}

// Write serializes publication, rejects an older concurrent observation and preserves complete reader generations. validationKey names the checks the caller applied to every record beyond Validate; see Catalog.Key.
func Write(ctx context.Context, folder string, generation Generation, validationKey string) error {
	if err := generation.Validate(); err != nil {
		return err
	}
	raw, err := json.Marshal(storedFile{Generation: generation, Key: validationKey})
	if err != nil {
		return err
	}
	if len(raw) > MaxBytes {
		return errors.New("model cache exceeds byte limit")
	}
	if !filepath.IsAbs(folder) {
		return errors.New("model cache folder must be absolute")
	}
	if err := os.MkdirAll(folder, 0700); err != nil {
		return err
	}
	resolved, err := resolveCacheFolder(folder)
	if err != nil {
		return err
	}
	info, err := os.Lstat(resolved)
	if err != nil {
		return err
	}
	// uio creates the folder with mode 700, so a wider mode means the user made it by hand; the model lists are written only where other users cannot replace them.
	if info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("model cache folder %s must be private; run: chmod 700 %s", resolved, textutil.ShellQuote(resolved))
	}
	destination := Path(resolved, generation.Source)
	descriptor, err := unix.Open(destination+".lock", unix.O_RDWR|unix.O_CREAT|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0600)
	if err != nil {
		return err
	}
	lock := os.NewFile(uintptr(descriptor), destination+".lock")
	defer func() { _ = lock.Close() }()
	info, err = lock.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return errors.New("model cache lock must be a private regular file")
	}
	lockContext, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for {
		err = unix.Flock(descriptor, unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) {
			return err
		}
		select {
		case <-lockContext.Done():
			return lockContext.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
	defer func() { _ = unix.Flock(descriptor, unix.LOCK_UN) }()
	if err := ctx.Err(); err != nil {
		return err
	}
	// Damaged content only holds data a refresh downloads again, so it is replaced. Any other failure, such as a symlink or a file other users can read, means something unexpected owns the path, and the refresh leaves it alone.
	previous, err := Read(resolved, generation.Source)
	if err != nil && !errors.Is(err, errDamaged) {
		return err
	}
	if previous != nil && previous.Observed.After(generation.Observed) {
		return errors.New("newer model observation already published")
	}
	file, err := os.CreateTemp(resolved, ".provider-models-*")
	if err != nil {
		return err
	}
	path := file.Name()
	defer func() { _ = os.Remove(path) }()
	if _, err := file.Write(raw); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	// The renamed file is complete and valid, so a failed directory sync at worst brings back the previous cache after a crash, which the next refresh replaces again.
	if err := os.Rename(path, destination); err != nil {
		return err
	}
	return syncDirectory(resolved)
}

// refusalPath names the empty file that remembers that a source gave no usable list.
func refusalPath(folder string, source Source) string {
	return Path(folder, source) + ".refused"
}

// RememberRefusal records that source answered without a usable list, so that prompts do not ask it again for as long as a list would count as current. The file holds nothing, and its modification time says when.
func RememberRefusal(folder string, source Source) error {
	if err := os.MkdirAll(folder, 0700); err != nil {
		return err
	}
	resolved, err := resolveCacheFolder(folder)
	if err != nil {
		return err
	}
	path := refusalPath(resolved, source)
	descriptor, err := unix.Open(path, unix.O_WRONLY|unix.O_CREAT|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0600)
	if err != nil {
		return err
	}
	now := time.Now()
	return errors.Join(unix.Close(descriptor), os.Chtimes(path, now, now))
}

// Refused reports whether RememberRefusal recorded source less than FreshFor ago.
func Refused(folder string, source Source, now time.Time) bool {
	resolved, err := resolveCacheFolder(folder)
	if err != nil {
		return false
	}
	info, err := os.Lstat(refusalPath(resolved, source))
	return err == nil && info.Mode().IsRegular() && now.Sub(info.ModTime()) <= FreshFor
}

// syncDirectory makes a rename in folder durable, so a crash cannot bring back the previous cache after Write reported success.
func syncDirectory(folder string) error {
	directory, err := os.Open(folder)
	if err != nil {
		return err
	}
	return errors.Join(directory.Sync(), directory.Close())
}
