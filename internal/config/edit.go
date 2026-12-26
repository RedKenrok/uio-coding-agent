package config

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"

	toml "github.com/pelletier/go-toml/v2"
	"golang.org/x/sys/unix"
)

// Encode turns a value typed on the command line into the literal stored in the settings file. People type `low` or `a,b`, not quoted file syntax, so the key's schema type decides how the text is read. Input that is already a valid literal of the right type is kept as written.
func Encode(key, input string) (string, error) {
	parts, err := ParseKey(key)
	if err != nil {
		return "", err
	}
	kind, err := leafType(parts)
	if err != nil {
		return "", err
	}
	if _, err := Literal(key, input); err == nil {
		return input, nil
	}
	text := strings.TrimSpace(input)
	var literal string
	switch kind {
	case "string":
		literal = quoteText(input)
	case "array":
		if commandKeys[key] && strings.Contains(text, ",") {
			return "", fmt.Errorf("%s holds commands, and a command can contain a comma, so a comma does not separate them here; repeat the key for each command (uio settings set %s 'go vet ./...' %s 'go test ./...'), or write a TOML array such as '[\"go test -tags a,b ./...\"]'", key, key, key)
		}
		var items []string
		if text != "" {
			if isIntegerArray(parts) {
				for _, item := range strings.Split(text, ",") {
					trimmed := strings.TrimSpace(item)
					if trimmed == "" {
						return "", fmt.Errorf("%s expects a comma-separated list of whole numbers", key)
					}
					items = append(items, trimmed)
				}
			} else {
				for _, item := range strings.Split(text, ",") {
					items = append(items, quoteText(strings.TrimSpace(item)))
				}
			}
		}
		literal = "[" + strings.Join(items, ", ") + "]"
	case "map":
		var items []string
		if text != "" {
			for _, item := range strings.Split(text, ",") {
				name, value, ok := strings.Cut(item, "=")
				if !ok {
					return "", fmt.Errorf("%s expects name=value pairs separated by commas", key)
				}
				items = append(items, quoteText(strings.TrimSpace(name))+" = "+quoteText(strings.TrimSpace(value)))
			}
		}
		literal = "{" + strings.Join(items, ", ") + "}"
	default:
		return "", fmt.Errorf("%s expects %s", key, typeName(kind))
	}
	if _, err := Literal(key, literal); err != nil {
		return "", err
	}
	return literal, nil
}

// quoteText writes text as a TOML string literal.
func quoteText(text string) string {
	encoded, _ := toml.Marshal(map[string]string{"v": text})
	return strings.TrimSpace(strings.TrimPrefix(string(encoded), "v = "))
}

// commandKeys are the list settings whose items are shell commands. A comma is common in a command, so their items are never split on commas.
var commandKeys = map[string]bool{"checks.commands": true, "hooks.after_edit": true, "hooks.after_run": true}

// isIntegerArray reports whether the setting named by parts stores a slice of integers rather than strings.
func isIntegerArray(parts []string) bool {
	entry, ok := scalar(Key(parts))
	if !ok || entry.value == nil {
		return false
	}
	fieldType := reflect.TypeOf(entry.value(&Settings{}))
	return fieldType != nil && fieldType.Kind() == reflect.Slice && fieldType.Elem().Kind() == reflect.Int
}

// EncodeValues turns the values typed for one key into the literal stored in the settings file. One value is read as Encode reads it. Several values, from a key repeated on the command line, are the items of a list, one item each, so an item can hold a comma.
func EncodeValues(key string, inputs []string) (string, error) {
	if len(inputs) == 1 {
		return Encode(key, inputs[0])
	}
	parts, err := ParseKey(key)
	if err != nil {
		return "", err
	}
	if kind, err := leafType(parts); err != nil {
		return "", err
	} else if kind != "array" {
		return "", fmt.Errorf("%s holds one value, so it can be given only once", key)
	}
	if isIntegerArray(parts) {
		trimmed := make([]string, len(inputs))
		for index, item := range inputs {
			trimmed[index] = strings.TrimSpace(item)
		}
		literal := "[" + strings.Join(trimmed, ", ") + "]"
		if _, err := Literal(key, literal); err != nil {
			return "", err
		}
		return literal, nil
	}
	encoded, err := toml.Marshal(map[string][]string{"v": inputs})
	if err != nil {
		return "", err
	}
	literal := strings.TrimSpace(strings.TrimPrefix(string(encoded), "v = "))
	if _, err := Literal(key, literal); err != nil {
		return "", err
	}
	return literal, nil
}

// typeName describes a setting type in the words an error message shows to the person who typed the value.
func typeName(kind string) string {
	switch kind {
	case "boolean":
		return "true or false"
	case "integer":
		return "a whole number"
	case "number":
		return "a number"
	case "array":
		return "a comma-separated list"
	case "map":
		return "name=value pairs"
	}
	return "text"
}

// Literal decodes a TOML value literal for key and checks it has the key's type.
func Literal(key, literal string) (any, error) {
	parts, err := ParseKey(key)
	if err != nil {
		return nil, err
	}
	kind, err := leafType(parts)
	if err != nil {
		return nil, err
	}
	var table map[string]any
	if err = toml.Unmarshal([]byte("value = "+literal), &table); err != nil || len(table) != 1 {
		return nil, fmt.Errorf("%s expects %s", key, typeName(kind))
	}
	value := table["value"]
	valid := false
	switch kind {
	case "string":
		_, valid = value.(string)
	case "boolean":
		_, valid = value.(bool)
	case "integer":
		_, valid = value.(int64)
	case "number":
		_, valid = value.(float64)
		if _, ok := value.(int64); ok {
			valid = true
		}
	case "array":
		items, ok := value.([]any)
		valid = ok
		intArray := isIntegerArray(parts)
		for _, item := range items {
			if intArray {
				if _, ok := item.(int64); !ok {
					valid = false
				}
			} else {
				if _, ok := item.(string); !ok {
					valid = false
				}
			}
		}
	case "map":
		entries, ok := value.(map[string]any)
		valid = ok
		for _, entry := range entries {
			if _, ok := entry.(string); !ok {
				valid = false
			}
		}
	}
	if !valid {
		return nil, fmt.Errorf("%s expects %s", key, typeName(kind))
	}
	return value, nil
}

// set stores value at the key path, creating the tables on the way.
func set(tree map[string]any, parts []string, value any) error {
	for _, part := range parts[:len(parts)-1] {
		child, ok := tree[part].(map[string]any)
		if !ok {
			if _, exists := tree[part]; exists {
				return fmt.Errorf("%s is not a table", part)
			}
			child = map[string]any{}
			tree[part] = child
		}
		tree = child
	}
	tree[parts[len(parts)-1]] = value
	return nil
}

// unset removes the key path and then every table on the path the removal left empty, so removing a record's last field does not leave an empty, invalid record behind.
func unset(tree map[string]any, parts []string) {
	if len(parts) > 1 {
		child, ok := tree[parts[0]].(map[string]any)
		if !ok {
			return
		}
		unset(child, parts[1:])
		if len(child) > 0 {
			return
		}
	}
	delete(tree, parts[0])
}

// Change is one key to write: Literal is the TOML value to store, or nil to remove the key.
type Change struct {
	Key     string
	Literal *string
}

// Edit applies one change, with the lock file beside the settings file; see EditMany.
func Edit(path, key string, literal *string, validate func([]byte) error) error {
	_, err := EditMany(path, "", []Change{{Key: key, Literal: literal}}, validate)
	return err
}

// EditMany serializes cooperating writers before reading, applies every change, then validates the result once and atomically replaces the target. Validating once lets a new provider record be created with all its required fields in one command, which separate writes could not do because each would leave the record incomplete. Only the lines of the changed keys change, so comments and layout stay; a file this cannot follow is written again in full. Changes that leave every setting as it was write nothing, so the file keeps its bytes and the trust given to them, and it reports false. lockDirectory holds the lock files (see lockConfig); empty puts the lock beside the settings file.
func EditMany(path, lockDirectory string, changes []Change, validate func([]byte) error) (bool, error) {
	type parsedChange struct {
		parts []string
		value any
		unset bool
	}
	parsed := make([]parsedChange, 0, len(changes))
	for _, change := range changes {
		parts, err := ParseKey(change.Key)
		if err != nil {
			return false, err
		}
		item := parsedChange{parts: parts, unset: change.Literal == nil}
		if change.Literal != nil {
			if item.value, err = Literal(change.Key, *change.Literal); err != nil {
				return false, err
			}
		}
		parsed = append(parsed, item)
	}
	resolvedPath, err := resolveConfigPath(path)
	if err != nil {
		return false, err
	}
	unlock, err := lockConfig(resolvedPath, lockDirectory)
	if err != nil {
		return false, err
	}
	defer unlock()
	content, err := os.ReadFile(resolvedPath)
	if err != nil && !os.IsNotExist(err) {
		return false, err
	}
	if len(content) > 1<<20 {
		return false, errors.New("config exceeds 1 MiB")
	}
	original, tree := map[string]any{}, map[string]any{}
	if toml.Unmarshal(content, &original) != nil || toml.Unmarshal(content, &tree) != nil {
		return false, errors.New("invalid TOML")
	}
	var textChanges []textChange
	for index, change := range parsed {
		// The file then holds only the new name of a renamed key, so the old one cannot hide the change.
		for old, rename := range renamedSettings {
			if rename.key == Key(change.parts) {
				if oldParts, err := splitKey(old); err == nil {
					unset(tree, oldParts)
					textChanges = append(textChanges, textChange{parts: oldParts, unset: true})
				}
			}
		}
		if change.unset {
			unset(tree, change.parts)
			textChanges = append(textChanges, textChange{parts: change.parts, unset: true})
		} else if err = set(tree, change.parts, change.value); err != nil {
			return false, err
		} else {
			textChanges = append(textChanges, textChange{parts: change.parts, literal: *changes[index].Literal})
		}
	}
	if reflect.DeepEqual(original, tree) {
		return false, nil
	}
	candidate, edited := editText(content, textChanges, tree)
	if !edited {
		if candidate, err = toml.Marshal(tree); err != nil {
			return false, err
		}
	}
	if len(candidate) > 1<<20 {
		return false, errors.New("config exceeds 1 MiB")
	}
	// Keys this version does not know stay in the file for the uio that wrote them, but are left out of the check, as they are when the file loads.
	checked := map[string]any{}
	if err = toml.Unmarshal(candidate, &checked); err != nil {
		return false, err
	}
	if _, err = upgradeLayer(resolvedPath, checked); err != nil {
		return false, err
	}
	if validate == nil {
		loaded, err := layered(layerFile{kind: "user_config", path: resolvedPath, tree: checked})
		if err == nil {
			err = validateSettings(loaded.Settings)
		}
		if err != nil {
			return false, err
		}
	} else if err = validate(candidate); err != nil {
		return false, err
	}
	if err = os.MkdirAll(filepath.Dir(resolvedPath), 0700); err != nil {
		return false, err
	}
	return true, replaceFile(resolvedPath, candidate)
}

// EditListItem adds or removes one item in a list setting under the file's lock without splitting the item on commas. When the key is not yet in the target file, fallback supplies the current effective items. Adding an item already present, or removing one that is absent, writes nothing and returns false.
func EditListItem(path, lockDirectory, key, value string, add bool, fallback []any, validate func([]byte) error) (bool, error) {
	parts, err := ParseKey(key)
	if err != nil {
		return false, err
	}
	kind, err := leafType(parts)
	if err != nil {
		return false, err
	}
	if kind != "array" {
		return false, fmt.Errorf("%s is not a list setting", key)
	}
	intArray := isIntegerArray(parts)
	var targetItem any = value
	if intArray {
		parsedInt, parseErr := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		if parseErr != nil {
			return false, fmt.Errorf("%s expects a whole number", key)
		}
		targetItem = parsedInt
	}
	resolvedPath, err := resolveConfigPath(path)
	if err != nil {
		return false, err
	}
	unlock, err := lockConfig(resolvedPath, lockDirectory)
	if err != nil {
		return false, err
	}
	defer unlock()
	content, err := os.ReadFile(resolvedPath)
	if err != nil && !os.IsNotExist(err) {
		return false, err
	}
	if len(content) > 1<<20 {
		return false, errors.New("config exceeds 1 MiB")
	}
	tree := map[string]any{}
	if toml.Unmarshal(content, &tree) != nil {
		return false, errors.New("invalid TOML")
	}
	current, exists := lookupTreeValue(tree, parts)
	var items []any
	if exists {
		rawSlice, ok := current.([]any)
		if !ok {
			return false, fmt.Errorf("%s is not a list", key)
		}
		items = append(items, rawSlice...)
	} else {
		items = append(items, fallback...)
	}
	var updated []any
	if add {
		for _, existing := range items {
			if reflect.DeepEqual(existing, targetItem) {
				return false, nil
			}
		}
		updated = append(items, targetItem)
	} else {
		removed := false
		for _, existing := range items {
			if reflect.DeepEqual(existing, targetItem) {
				removed = true
				continue
			}
			updated = append(updated, existing)
		}
		if !removed {
			return false, nil
		}
	}
	literal, err := encodeArrayLiteral(key, updated, intArray)
	if err != nil {
		return false, err
	}
	decoded, err := Literal(key, literal)
	if err != nil {
		return false, err
	}
	var textChanges []textChange
	for old, rename := range renamedSettings {
		if rename.key == Key(parts) {
			if oldParts, splitErr := splitKey(old); splitErr == nil {
				unset(tree, oldParts)
				textChanges = append(textChanges, textChange{parts: oldParts, unset: true})
			}
		}
	}
	if err = set(tree, parts, decoded); err != nil {
		return false, err
	}
	textChanges = append(textChanges, textChange{parts: parts, literal: literal})
	candidate, edited := editText(content, textChanges, tree)
	if !edited {
		if candidate, err = toml.Marshal(tree); err != nil {
			return false, err
		}
	}
	if len(candidate) > 1<<20 {
		return false, errors.New("config exceeds 1 MiB")
	}
	checked := map[string]any{}
	if err = toml.Unmarshal(candidate, &checked); err != nil {
		return false, err
	}
	if _, err = upgradeLayer(resolvedPath, checked); err != nil {
		return false, err
	}
	if validate == nil {
		loaded, loadErr := layered(layerFile{kind: "user_config", path: resolvedPath, tree: checked})
		if loadErr == nil {
			loadErr = validateSettings(loaded.Settings)
		}
		if loadErr != nil {
			return false, loadErr
		}
	} else if err = validate(candidate); err != nil {
		return false, err
	}
	if err = os.MkdirAll(filepath.Dir(resolvedPath), 0700); err != nil {
		return false, err
	}
	return true, replaceFile(resolvedPath, candidate)
}

// lookupTreeValue walks nested tables in tree for parts and reports whether the leaf is present.
func lookupTreeValue(tree map[string]any, parts []string) (any, bool) {
	current := tree
	for _, part := range parts[:len(parts)-1] {
		child, ok := current[part].(map[string]any)
		if !ok {
			return nil, false
		}
		current = child
	}
	value, ok := current[parts[len(parts)-1]]
	return value, ok
}

// encodeArrayLiteral marshals a validated slice of strings or whole numbers as a single TOML array literal.
func encodeArrayLiteral(key string, items []any, intArray bool) (string, error) {
	if intArray {
		parts := make([]string, 0, len(items))
		for _, item := range items {
			switch typed := item.(type) {
			case int64:
				parts = append(parts, strconv.FormatInt(typed, 10))
			case int:
				parts = append(parts, strconv.Itoa(typed))
			default:
				return "", fmt.Errorf("%s expects a list of whole numbers", key)
			}
		}
		return "[" + strings.Join(parts, ", ") + "]", nil
	}
	stringsList := make([]string, 0, len(items))
	for _, item := range items {
		text, ok := item.(string)
		if !ok {
			return "", fmt.Errorf("%s expects a list of strings", key)
		}
		stringsList = append(stringsList, text)
	}
	encoded, err := toml.Marshal(map[string][]string{"v": stringsList})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(strings.TrimPrefix(string(encoded), "v = ")), nil
}

// fileOwnerUID returns the owning user ID of info, overridden in tests to verify refusal of paths owned by another user without needing root or a second OS account.
var fileOwnerUID = func(info os.FileInfo) (uint32, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return stat.Uid, true
}

// safeOwned reports whether info belongs to the current user or root.
func safeOwned(info os.FileInfo) bool {
	uid, ok := fileOwnerUID(info)
	return ok && (uid == uint32(os.Geteuid()) || uid == 0)
}

// safeDirectory reports whether info is a directory belonging to the current user or root and not writable by group or others (allowing root-owned sticky system temp directories such as /tmp).
func safeDirectory(info os.FileInfo) bool {
	if !info.IsDir() {
		return false
	}
	uid, ok := fileOwnerUID(info)
	if !ok || (uid != uint32(os.Geteuid()) && uid != 0) {
		return false
	}
	if info.Mode().Perm()&0o022 != 0 {
		return uid == 0 && info.Mode()&os.ModeSticky != 0
	}
	return true
}

// resolveConfigPath verifies a settings file path and resolves any trusted symlinks once so locking and atomic replacement preserve the symlink itself. A symlink is accepted only when the link, its parent folder and every folder on the resolved path belong to the user or root and are not writable by group or others.
func resolveConfigPath(path string) (string, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	var missing []string
	deepestExisting := ""
	sawSymlink := false
	for current := absolute; ; current = filepath.Dir(current) {
		info, statErr := os.Lstat(current)
		if os.IsNotExist(statErr) {
			if deepestExisting == "" {
				missing = append([]string{filepath.Base(current)}, missing...)
			}
		} else if statErr != nil {
			return "", statErr
		} else {
			if deepestExisting == "" {
				deepestExisting = current
			}
			if info.Mode()&os.ModeSymlink != 0 {
				sawSymlink = true
				if !safeOwned(info) {
					return "", fmt.Errorf("unsafe config path %s: symlink must belong to you or root", current)
				}
				parent := filepath.Dir(current)
				parentInfo, parentErr := os.Lstat(parent)
				if parentErr != nil {
					return "", parentErr
				}
				if parentInfo.Mode()&os.ModeSymlink == 0 && !safeDirectory(parentInfo) {
					return "", fmt.Errorf("unsafe config path %s: folder %s must belong to you or root and not be writable by group or others", current, parent)
				}
			} else if current == absolute && !info.Mode().IsRegular() {
				return "", errors.New("unsafe config path")
			}
		}
		if current == filepath.Dir(current) {
			break
		}
	}
	if !sawSymlink {
		return absolute, nil
	}
	resolvedExisting, err := filepath.EvalSymlinks(deepestExisting)
	if err != nil {
		return "", fmt.Errorf("unsafe config path %s: %w", deepestExisting, err)
	}
	for current := resolvedExisting; ; current = filepath.Dir(current) {
		info, statErr := os.Lstat(current)
		if statErr != nil {
			return "", statErr
		}
		if current == resolvedExisting && len(missing) == 0 {
			if !info.Mode().IsRegular() || !safeOwned(info) || info.Mode().Perm()&0o022 != 0 {
				return "", fmt.Errorf("unsafe config path %s: target must be a regular file owned by you or root and not writable by group or others", current)
			}
		} else if !safeDirectory(info) {
			return "", fmt.Errorf("unsafe config path %s: folder %s must belong to you or root and not be writable by group or others", path, current)
		}
		if current == filepath.Dir(current) {
			break
		}
	}
	if len(missing) == 0 {
		return resolvedExisting, nil
	}
	return filepath.Join(append([]string{resolvedExisting}, missing...)...), nil
}

// lockConfig takes the exclusive lock that serializes cooperating writers of one settings file and returns the function that releases it. The settings file itself cannot be locked, because a save renames a new file over it, and the lock file is never removed, because removing it while a writer waits would let two writers hold different lock files. So the lock files live in lockDirectory, named after the settings file's absolute path, which keeps them out of the project. Without a lockDirectory the lock sits beside the settings file.
func lockConfig(path, lockDirectory string) (func(), error) {
	lockPath := path + ".lock"
	if lockDirectory != "" {
		absolute, err := filepath.Abs(path)
		if err != nil {
			return nil, err
		}
		digest := sha256.Sum256([]byte(absolute))
		lockPath = filepath.Join(lockDirectory, "settings-locks", hex.EncodeToString(digest[:16])+".lock")
	}
	if err := os.MkdirAll(filepath.Dir(lockPath), 0700); err != nil {
		return nil, err
	}
	descriptor, err := unix.Open(lockPath, unix.O_CREAT|unix.O_RDWR|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	lock := os.NewFile(uintptr(descriptor), lockPath)
	lockInfo, err := lock.Stat()
	if err == nil && !lockInfo.Mode().IsRegular() {
		err = errors.New("unsafe config lock path")
	}
	if err == nil {
		err = unix.Flock(descriptor, unix.LOCK_EX)
	}
	if err != nil {
		// The lock was never taken, so closing the handle is all the cleanup there is.
		_ = lock.Close()
		return nil, err
	}
	return func() {
		_ = unix.Flock(descriptor, unix.LOCK_UN)
		_ = lock.Close()
	}, nil
}

// replaceFile writes content beside path and renames it over path, so a reader never sees a half-written file.
func replaceFile(path string, content []byte) error {
	temporary, err := os.CreateTemp(filepath.Dir(path), ".settings-*")
	if err != nil {
		return err
	}
	// After a successful rename the temporary name no longer exists, so this only removes a file left by a failure.
	defer func() { _ = os.Remove(temporary.Name()) }()
	if err = temporary.Chmod(0600); err == nil {
		_, err = temporary.Write(content)
	}
	if err == nil {
		err = temporary.Sync()
	}
	closeErr := temporary.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(temporary.Name(), path)
}
