package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"

	toml "github.com/pelletier/go-toml/v2"
	"github.com/pelletier/go-toml/v2/unstable"
	"golang.org/x/sys/unix"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/discovery"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// Key joins key parts into the dotted form used in settings files and listings. A part with characters outside letters, digits, underscore and dash is quoted, so the key can be parsed back unchanged.
func Key(parts []string) string {
	joined := make([]string, len(parts))
	for index, part := range parts {
		if part != "" && strings.IndexFunc(part, func(character rune) bool {
			return (character < 'a' || character > 'z') && (character < 'A' || character > 'Z') && (character < '0' || character > '9') && character != '_' && character != '-'
		}) < 0 {
			joined[index] = part
		} else {
			joined[index] = strconv.Quote(part)
		}
	}
	return strings.Join(joined, ".")
}

// ParseKey splits a dotted setting key into its parts and checks that it names a public leaf setting. It reuses the TOML parser so quoting follows the same rules as settings files.
func ParseKey(key string) ([]string, error) {
	// A renamed key that keeps its meaning is read and written under its new name.
	if rename := renamedSettings[key]; rename.keepsValue {
		key = rename.key
	}
	parts, err := splitKey(key)
	if err != nil {
		return nil, err
	}
	if _, err := leafType(parts); err != nil {
		return nil, err
	}
	return parts, nil
}

// splitKey splits a dotted key into its parts without checking that it names a setting.
func splitKey(key string) ([]string, error) {
	var parser unstable.Parser
	parser.Reset([]byte(key + " = 0"))
	if !parser.NextExpression() || parser.Expression().Kind != unstable.KeyValue {
		return nil, errors.New("invalid setting key")
	}
	var parts []string
	iterator := parser.Expression().Key()
	for iterator.Next() {
		parts = append(parts, string(iterator.Node().Data))
	}
	if parser.NextExpression() || parser.Error() != nil {
		return nil, errors.New("invalid setting key")
	}
	return parts, nil
}

// leafType names the type of a setting leaf, as Entry.Type does. Scalar keys come from the settings table; provider and model leaves come from the record types, whose map keys are names chosen by the user.
func leafType(parts []string) (string, error) {
	if len(parts) == 0 || parts[0] != "providers" && parts[0] != "models" {
		if entry, ok := scalar(Key(parts)); ok {
			return entry.Type, nil
		}
		prefix := Key(parts) + "."
		for _, entry := range scalars {
			if strings.HasPrefix(entry.Key, prefix) {
				return "", errors.New("expected a public leaf setting")
			}
		}
		return "", unknownSetting(Key(parts))
	}
	currentType := reflect.TypeFor[Settings]()
	for _, part := range parts {
		if currentType.Kind() == reflect.Map {
			currentType = currentType.Elem()
			continue
		}
		if currentType.Kind() != reflect.Struct {
			return "", errors.New("expected a public leaf setting")
		}
		found := false
		for i := 0; i < currentType.NumField(); i++ {
			field := currentType.Field(i)
			if name := field.Tag.Get("toml"); name != "-" && name == part {
				currentType = field.Type
				found = true
				break
			}
		}
		if !found {
			return "", unknownSetting(Key(parts))
		}
	}
	if currentType.Kind() == reflect.Struct || currentType.Kind() == reflect.Map && currentType.Elem().Kind() == reflect.Struct {
		return "", errors.New("expected a public leaf setting")
	}
	return leafKind(currentType), nil
}

// Tree is the settings as a TOML tree. Fields that only a missing value can express are left out: an empty subagent choice inherits the primary one. Omitted executable hints are left out too, so a file that never set them does not show an empty list as configured. Loaded.tree also keeps subagent choices that a file set to empty.
func Tree(settings Settings) map[string]any {
	encoded, err := toml.Marshal(settings)
	if err != nil {
		panic(err)
	}
	var tree map[string]any
	if err = toml.Unmarshal(encoded, &tree); err != nil {
		panic(err)
	}
	if settings.Tools.ExecutableHints == nil {
		delete(tree["tools"].(map[string]any), "executable_hints")
	}
	subagents := tree["subagents"].(map[string]any)
	if settings.Subagents.Model == "" {
		delete(subagents, "model")
	}
	if settings.Subagents.Effort == "" {
		delete(subagents, "effort")
	}
	return tree
}

// walk calls visit for every leaf of a TOML tree with its key path. An effort map is one leaf, because it is set and inherited as a whole.
func walk(tree map[string]any, parts []string, visit func([]string, any)) {
	for key, value := range tree {
		path := append(slices.Clone(parts), key)
		if child, ok := value.(map[string]any); ok && key != "effort_map" {
			walk(child, path, visit)
		} else {
			visit(path, value)
		}
	}
}

// flatten turns a TOML tree into a map from dotted leaf key to value.
func flatten(tree map[string]any) map[string]any {
	flat := map[string]any{}
	walk(tree, nil, func(parts []string, value any) { flat[Key(parts)] = value })
	return flat
}

// merge applies field presence, including explicit empty and false values.
func merge(destination, source map[string]any) {
	for key, value := range source {
		if child, ok := value.(map[string]any); ok && key != "effort_map" {
			base, _ := destination[key].(map[string]any)
			if base == nil {
				base = map[string]any{}
				destination[key] = base
			}
			merge(base, child)
		} else {
			destination[key] = value
		}
	}
}

// ReadLayer reads one settings file into a TOML tree, with a warning for each key it changed to fit this version (see upgradeLayer). An empty path or, unless required, a missing file gives an empty tree. The file is opened without blocking and must be a regular file under 1 MiB, so a FIFO or a huge file cannot stall or exhaust a command.
func ReadLayer(path string, required bool) (map[string]any, []string, error) {
	tree, warnings, _, err := readLayer(path, required)
	return tree, warnings, err
}

// readLayer is ReadLayer that also returns the bytes it parsed, or nil for a missing file. The trust check hashes those bytes, so it judges exactly the content uio loaded, even if the file changes right after.
func readLayer(path string, required bool) (map[string]any, []string, []byte, error) {
	if path == "" {
		return map[string]any{}, nil, nil, nil
	}
	descriptor, err := unix.Open(path, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		if os.IsNotExist(err) && !required {
			return map[string]any{}, nil, nil, nil
		}
		return nil, nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	file := os.NewFile(uintptr(descriptor), path)
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, nil, nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, nil, fmt.Errorf("%s: config must be a regular file", path)
	}
	content, err := io.ReadAll(io.LimitReader(file, (1<<20)+1))
	if err != nil {
		return nil, nil, nil, err
	}
	if len(content) > 1<<20 {
		return nil, nil, nil, fmt.Errorf("%s: config exceeds 1 MiB", path)
	}
	var tree map[string]any
	if err = toml.Unmarshal(content, &tree); err != nil {
		return nil, nil, nil, fmt.Errorf("%s: invalid TOML", path)
	}
	// sandbox.network also accepts true and false, for on and off, which is how an on and off setting is usually written; the rest of uio sees only the mode names.
	if sandbox, ok := tree["sandbox"].(map[string]any); ok {
		if network, ok := sandbox["network"].(bool); ok {
			sandbox["network"] = map[bool]string{true: "on", false: "off"}[network]
		}
	}
	// tools.minify_output used to be a boolean; true maps to "auto" and false maps to "off" so older settings files keep working.
	if toolsSection, ok := tree["tools"].(map[string]any); ok {
		if minify, ok := toolsSection["minify_output"].(bool); ok {
			toolsSection["minify_output"] = map[bool]string{true: "auto", false: "off"}[minify]
		}
	}
	warnings, err := upgradeLayer(path, tree)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	return tree, warnings, content, nil
}

// upgradeLayer makes a settings file written for another uio version readable, and returns a warning for each change. A renamed key moves to its new name, unless the file also sets the new one. A key this version does not know is dropped: it may come from a newer uio, as a shared .agents/uio.toml often does, or be a typo, which the warning's suggestion shows. A known key with an invalid value is still an error, because guessing a value is worse than stopping.
func upgradeLayer(path string, tree map[string]any) ([]string, error) {
	var warnings []string
	for _, old := range RenamedKeys() {
		oldParts, _ := splitKey(old)
		value, found := lookup(tree, oldParts)
		if !found {
			continue
		}
		remove(tree, oldParts)
		rename := renamedSettings[old]
		if !rename.keepsValue {
			warnings = append(warnings, fmt.Sprintf("%s: setting %q was replaced by %q, which counts differently, so its value is ignored", path, old, rename.key))
			continue
		}
		newParts, _ := splitKey(rename.key)
		if _, set := lookup(tree, newParts); !set {
			put(tree, newParts, value)
		}
		warnings = append(warnings, fmt.Sprintf("%s: setting %q is now called %q; uio uses its value, but rename it in the file", path, old, rename.key))
	}
	content, err := toml.Marshal(tree)
	if err != nil {
		return nil, err
	}
	unknown, err := unknownKeys(content)
	if err != nil {
		return nil, err
	}
	for _, parts := range unknown {
		remove(tree, parts)
		warnings = append(warnings, fmt.Sprintf("%s: uio ignores %s", path, unknownSetting(Key(parts))))
	}
	return warnings, nil
}

// unknownKeys decodes a file on its own and returns the keys the schema does not have, without requiring a partial record to be complete. Any other decoding problem, such as a value of the wrong type, is an error.
func unknownKeys(content []byte) ([][]string, error) {
	var schema Settings
	err := toml.NewDecoder(bytes.NewReader(content)).DisallowUnknownFields().Decode(&schema)
	if err == nil {
		return nil, nil
	}
	var missing *toml.StrictMissingError
	if !errors.As(err, &missing) {
		return nil, errors.New("invalid TOML public settings schema")
	}
	keys := make([][]string, 0, len(missing.Errors))
	for _, decodeError := range missing.Errors {
		keys = append(keys, decodeError.Key())
	}
	// A wrong type next to an unknown key must still be refused, so the rest of the file is checked again without the unknown keys.
	var tree map[string]any
	if err = toml.Unmarshal(content, &tree); err != nil {
		return nil, err
	}
	for _, parts := range keys {
		remove(tree, parts)
	}
	if content, err = toml.Marshal(tree); err != nil {
		return nil, err
	}
	if err = toml.NewDecoder(bytes.NewReader(content)).DisallowUnknownFields().Decode(&schema); err != nil {
		return nil, errors.New("invalid TOML public settings schema")
	}
	return keys, nil
}

// lookup returns the value at parts in a TOML tree.
func lookup(tree map[string]any, parts []string) (any, bool) {
	var current any = tree
	for _, part := range parts {
		table, ok := current.(map[string]any)
		if !ok {
			return nil, false
		}
		if current, ok = table[part]; !ok {
			return nil, false
		}
	}
	return current, true
}

// remove deletes the value at parts from a TOML tree, and the tables that this leaves empty.
func remove(tree map[string]any, parts []string) {
	if len(parts) == 0 {
		return
	}
	if len(parts) == 1 {
		delete(tree, parts[0])
		return
	}
	if table, ok := tree[parts[0]].(map[string]any); ok {
		remove(table, parts[1:])
		if len(table) == 0 {
			delete(tree, parts[0])
		}
	}
}

// put sets the value at parts in a TOML tree, creating the tables on the way.
func put(tree map[string]any, parts []string, value any) {
	for _, part := range parts[:len(parts)-1] {
		table, ok := tree[part].(map[string]any)
		if !ok {
			table = map[string]any{}
			tree[part] = table
		}
		tree = table
	}
	tree[parts[len(parts)-1]] = value
}

// renamed is the key that replaced an older one. keepsValue is false when the new key counts in other units, so the old value would mean something else under it.
type renamed struct {
	key        string
	keepsValue bool
}

// renamedSettings maps a key that older settings files may still hold to the key that replaced it. A file keeps working with the old name, with a warning, and "uio settings set" writes the new name. Remove an entry only in a release whose notes say so, at least three releases after the rename.
var renamedSettings = map[string]renamed{
	"retention.unnamed_days":         {"retention.inactive_days", true},
	"limits.tool_output_model_bytes": {"tools.output_tokens", false},
}

// formerKeys maps a key that was renamed before the first release to its current name. Unlike renamedSettings, no settings file can hold one, so an old key stays unknown; it only makes the error name the key that replaced it.
var formerKeys = map[string]string{
	"max_steps":                       "limits.max_steps",
	"limits.run_token_budget":         "limits.max_tokens",
	"limits.run_timeout_seconds":      "limits.timeout_seconds",
	"limits.max_subagents":            "subagents.max_count",
	"limits.subagent_token_budget":    "subagents.max_tokens",
	"limits.tool_timeout_seconds":     "tools.timeout_seconds",
	"limits.max_parallel_commands":    "tools.max_parallel_commands",
	"limits.tool_output_model_tokens": "tools.output_tokens",
	"hooks.check":                     "checks.commands",
	"hooks.check_attempts":            "checks.attempts",
}

// RenamedKeys lists the old keys that settings files may still hold, sorted.
func RenamedKeys() []string {
	return slices.Sorted(maps.Keys(renamedSettings))
}

// unknownSetting describes a key that names no setting. It names the replacement of a renamed key, or else the nearest existing key, so the user can correct a typo without listing every key.
func unknownSetting(key string) error {
	if replacement := renamedSettings[key].key; replacement != "" {
		return fmt.Errorf("unknown setting %q; use %q", key, replacement)
	}
	if replacement := formerKeys[key]; replacement != "" {
		return fmt.Errorf("unknown setting %q; it is now %q", key, replacement)
	}
	if nearest := nearestKey(key, knownKeys(key)); nearest != "" {
		return fmt.Errorf("unknown setting %q; did you mean %s?", key, nearest)
	}
	return fmt.Errorf("unknown setting %q; run \"uio settings describe\" to list every key", key)
}

// nearestKey finds the key a typo most likely meant. It compares whole keys first, then only the last part, so a right name under the wrong table, such as limits.max_step for max_steps, is still found.
func nearestKey(key string, candidates []string) string {
	if nearest := textutil.Nearest(key, candidates); nearest != "" {
		return nearest
	}
	lastPart := func(text string) string { return text[strings.LastIndex(text, ".")+1:] }
	byLastPart := map[string]string{}
	var lastParts []string
	for _, candidate := range candidates {
		part := lastPart(candidate)
		if _, seen := byLastPart[part]; !seen {
			byLastPart[part] = candidate
			lastParts = append(lastParts, part)
		}
	}
	return byLastPart[textutil.Nearest(lastPart(key), lastParts)]
}

// knownKeys lists the keys a typo of key may have meant: the scalar keys, and for a provider or model key the fields of that same record, so the suggestion keeps the record name the user typed.
func knownKeys(key string) []string {
	parts, err := splitKey(key)
	if err == nil && len(parts) >= 3 && (parts[0] == "providers" || parts[0] == "models") {
		var keys []string
		for path := range recordLeaves[parts[0]] {
			keys = append(keys, Key(append([]string{parts[0], parts[1]}, strings.Split(path, ".")...)))
		}
		sort.Strings(keys)
		return keys
	}
	keys := make([]string, len(scalars))
	for index, entry := range scalars {
		keys[index] = entry.Key
	}
	return keys
}

// decode reads a complete tree into the schema, adding the fixed limits no file sets.
func decode(tree map[string]any) (Settings, error) {
	var settings Settings
	encoded, err := toml.Marshal(tree)
	if err != nil {
		return settings, err
	}
	err = toml.NewDecoder(bytes.NewReader(encoded)).DisallowUnknownFields().Decode(&settings)
	settings.applyInternalDefaults()
	return settings, err
}

// DecodeModels reads [models] tables, given as a TOML tree keyed by model name, into records. It is the decoding settings files go through, so a record assembled from separate fields is checked against the same schema.
func DecodeModels(models map[string]any) (map[string]Capability, error) {
	settings, err := decode(map[string]any{"models": models})
	return settings.Models, err
}

// layerFile is one settings file's decoded content and where it came from.
type layerFile struct {
	kind, path string
	tree       map[string]any
}

// layered merges files in order over the built-in defaults, recording each file's keys as a layer and the last file to set a key as its origin. It does not validate, because edit validation checks each combination of files on its own.
func layered(files ...layerFile) (Loaded, error) {
	defaults := Defaults()
	discoveredOIU := DiscoverOIU()
	userOverridesOIUBaseURL := hasUserOIUBaseURL(files)
	if discoveredOIU.Err != nil && !userOverridesOIUBaseURL {
		return Loaded{}, discoveredOIU.Err
	}
	if discoveredOIU.Found && discoveredOIU.Err == nil {
		defaults.Providers[OIUProviderName] = discoveredOIU.Endpoint
	}
	tree := Tree(defaults)
	loaded := Loaded{Layers: map[string]map[string]any{"builtin": flatten(tree)}, Origins: map[string]core.SettingOrigin{}, files: map[string]map[string]any{}}
	oiuPrefix := "providers." + OIUProviderName + "."
	for key := range loaded.Layers["builtin"] {
		if discoveredOIU.Found && discoveredOIU.Err == nil && strings.HasPrefix(key, oiuPrefix) {
			loaded.Origins[key] = core.SettingOrigin{Kind: "oiu_discovery", Path: discoveredOIU.Path, Key: key}
		} else {
			loaded.Origins[key] = core.SettingOrigin{Kind: "builtin", Key: key}
		}
	}
	for _, layer := range files {
		loaded.files[layer.kind] = layer.tree
		loaded.Layers[layer.kind] = flatten(layer.tree)
		for key := range loaded.Layers[layer.kind] {
			loaded.Origins[key] = core.SettingOrigin{Kind: layer.kind, Path: layer.path, Key: key}
		}
		combined := map[string][]any{}
		for _, parts := range combinedLists {
			combined[Key(parts)] = combinedList(tree, layer.tree, parts)
		}
		merge(tree, layer.tree)
		for _, parts := range combinedLists {
			if list := combined[Key(parts)]; list != nil {
				put(tree, parts, list)
			}
		}
	}
	var err error
	loaded.Settings, err = decode(tree)
	if err == nil && discoveredOIU.Found && discoveredOIU.Err == nil && discoveredOIU.Endpoint.KeyFile != "" && !userOverridesOIUBaseURL {
		if endpoint, ok := loaded.Providers[OIUProviderName]; ok && endpoint.URL == discoveredOIU.Endpoint.URL {
			endpoint.KeyFile = discoveredOIU.Endpoint.KeyFile
			loaded.Providers[OIUProviderName] = endpoint
		}
	}
	if err == nil {
		err = projectRestrictions(files)
	}
	return loaded, err
}

// combinedLists are the settings whose lists add up over the settings files, because each entry makes the sandbox stricter: a project file must not make the user's own secret files readable by setting a list of its own.
var combinedLists = [][]string{{"sandbox", "hidden_files"}, {"sandbox", "protected_paths"}}

// combinedList is the list at parts in the tree with the entries of a settings file added, or nil when either has no list there. A value of another type is left to the decoder, which names the mistake.
func combinedList(tree, source map[string]any, parts []string) []any {
	earlier, _ := lookup(tree, parts)
	later, _ := lookup(source, parts)
	earlierList, isList := earlier.([]any)
	laterList, isLaterList := later.([]any)
	if !isList || !isLaterList {
		return nil
	}
	combined := append([]any{}, earlierList...)
	for _, item := range laterList {
		if !slices.Contains(combined, item) {
			combined = append(combined, item)
		}
	}
	return combined
}

// hasUserOIUBaseURL reports whether any user_config layer explicitly configures providers.oiu.base_url.
func hasUserOIUBaseURL(files []layerFile) bool {
	for _, layer := range files {
		if layer.kind != "user_config" {
			continue
		}
		providersTable, ok := layer.tree["providers"].(map[string]any)
		if !ok {
			continue
		}
		oiuTable, ok := providersTable[OIUProviderName].(map[string]any)
		if !ok {
			continue
		}
		if baseURL, ok := oiuTable["base_url"].(string); ok && strings.TrimSpace(baseURL) != "" {
			return true
		}
	}
	return false
}

// projectRestrictions refuses what a project file may not set. A provider record decides where uio sends the conversation and which environment variable it sends as the API key, so a cloned repository that could set one would receive the user's key and code. sandbox.editable_paths opens files that start programs outside the sandbox. Only the user's own settings file can set them.
func projectRestrictions(files []layerFile) error {
	userPath := ""
	for _, layer := range files {
		if layer.kind == "user_config" {
			userPath = layer.path
		}
	}
	for _, layer := range files {
		if layer.kind != "project_config" {
			continue
		}
		if _, found := lookup(layer.tree, []string{"sandbox", "editable_paths"}); found {
			return fmt.Errorf("the project settings file %s sets sandbox.editable_paths, but this setting is only read from the user settings file %s; move it there with uio settings set", textutil.ShellQuote(layer.path), textutil.ShellQuote(userPath))
		}
		if _, found := layer.tree["providers"]; !found {
			return nil
		}
		keys := slices.Sorted(maps.Keys(flatten(map[string]any{"providers": layer.tree["providers"]})))
		key := "providers"
		if len(keys) > 0 {
			key = keys[0]
		}
		return fmt.Errorf("the project settings file %s sets %s, but provider settings are only read from the user settings file %s; move them there with uio settings set", textutil.ShellQuote(layer.path), key, textutil.ShellQuote(userPath))
	}
	return nil
}

// LoadProject loads the user settings file and the given project file, which may be empty.
func LoadProject(project string) (Loaded, error) {
	path, err := Path()
	if err != nil {
		return Loaded{}, err
	}
	return LoadPaths(path, project)
}

// LoadPaths loads the user settings file at path, which may not exist yet, and the selected project file, if any, and validates what settings decide on their own.
func LoadPaths(path, project string) (Loaded, error) {
	user, userWarnings, err := ReadLayer(path, false)
	if err != nil {
		return Loaded{}, err
	}
	selected, projectWarnings, content, err := readLayer(project, project != "")
	if err != nil {
		return Loaded{}, err
	}
	loaded, err := layered(layerFile{"user_config", path, user}, layerFile{"project_config", project, selected})
	if content != nil {
		hash := sha256.Sum256(content)
		loaded.ProjectHash = hex.EncodeToString(hash[:])
	}
	loaded.Warnings = append(userWarnings, projectWarnings...)
	if err != nil {
		return loaded, fmt.Errorf("settings (%s, %s): %w", path, project, err)
	}
	loaded.Path = path
	loaded.ProjectPath = project
	if err := validateSettings(loaded.Settings); err != nil {
		return loaded, err
	}
	return loaded, nil
}

// ProjectPaths finds the nearest .agents/uio.toml walking upward from the start folder to the project boundary, matching AGENTS.md and .agents/skills discovery. It returns an empty path when none exists.
func ProjectPaths(paths discovery.Paths) (string, error) {
	for _, directory := range paths.Directories() {
		candidate := filepath.Join(directory, ".agents", "uio.toml")
		_, err := os.Stat(candidate)
		if err == nil {
			return candidate, nil
		}
		if !os.IsNotExist(err) {
			return "", fmt.Errorf("%s: %w", candidate, err)
		}
	}
	return "", nil
}

// LoadDirectory discovers the project folders from directory and loads the settings that apply there. Path selection is fixed until admission so settings and context cannot choose different roots.
func LoadDirectory(directory string) (Loaded, error) {
	paths, err := discovery.Locate(directory)
	if err != nil {
		return Loaded{}, err
	}
	project, err := ProjectPaths(paths)
	if err != nil {
		return Loaded{}, err
	}
	return loadDiscovered(paths, project)
}

// LoadDirectoryWithProject discovers the project folders from directory like LoadDirectory, but loads the given project settings file, which may be empty, instead of the one found there. A new subagent uses the file its root conversation selected, because the subagent runs outside the shell sandbox and a sandboxed command can write a settings file into any folder it may change.
func LoadDirectoryWithProject(directory, project string) (Loaded, error) {
	paths, err := discovery.Locate(directory)
	if err != nil {
		return Loaded{}, err
	}
	return loadDiscovered(paths, project)
}

// loadDiscovered loads the user settings and the project file and keeps the discovered folders with them.
func loadDiscovered(paths discovery.Paths, project string) (Loaded, error) {
	loaded, err := LoadProject(project)
	loaded.Discovery = &paths
	return loaded, err
}

// validateSettings checks everything settings decide on their own. Model records are checked by the models package, because a file may assert only some fields of a record that the catalog completes.
func validateSettings(settings Settings) error {
	if err := settings.ValidateProviders(); err != nil {
		return err
	}
	return settings.ValidateLimits()
}
