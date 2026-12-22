package app

import (
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/cli"
	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/models"
	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// completionData is what all three shells complete, gathered once from the command table, the default providers and the settings registry.
type completionData struct {
	commands  []string
	words     map[string][]string
	flags     map[string][]string
	keys      []string
	providers []string
}

// gatherCompletions collects per-subcommand flags and positional words from commands, default providers and the settings registry.
func gatherCompletions(commands []command) completionData {
	data := completionData{words: map[string][]string{}, flags: map[string][]string{}}
	defaults := config.Defaults()
	for name := range defaults.Providers {
		data.providers = append(data.providers, name)
	}
	slices.Sort(data.providers)
	for _, entry := range models.Registry(defaultCatalog()) {
		if !catalogKey(entry.Key) {
			data.keys = append(data.keys, entry.Key)
		}
	}
	for _, candidate := range commands {
		if !candidate.Implicit && !candidate.Hidden {
			data.commands = append(data.commands, candidate.Name)
			data.commands = append(data.commands, candidate.Aliases...)
		}
	}
	for _, candidate := range commands {
		if candidate.Hidden {
			continue
		}
		positional := slices.Clone(candidate.Words)
		switch candidate.Name {
		case "help":
			for _, topic := range commands {
				if !topic.Hidden {
					positional = append(positional, topic.Name)
				}
			}
			for _, topic := range helpTopics {
				positional = append(positional, topic.Name)
			}
		case "undo", "redo", "diff":
			positional = append(positional, "--")
		case "models":
			positional = append(positional, data.providers...)
		}
		flagList := slices.Clone(candidate.Flags)
		combined := append(slices.Clone(positional), flagList...)
		for _, name := range append([]string{candidate.Name}, candidate.Aliases...) {
			data.words[name] = combined
			data.flags[name] = flagList
		}
	}
	return data
}

// defaultCatalog is the catalog of the default settings, used by completions and generated reference tables.
func defaultCatalog() models.Catalog {
	catalog, err := models.Load(config.Loaded{Settings: config.Defaults()})
	if err != nil {
		panic(err)
	}
	return catalog
}

// words joins candidates with spaces, the separator all three shells accept for a list of completions.
func words(list []string) string { return strings.Join(list, " ") }

// flagByName returns the cli.Flag whose canonical first name matches canonical, or nil.
func flagByName(canonical string) *cli.Flag {
	for index := range cli.Flags {
		if len(cli.Flags[index].Names) > 0 && cli.Flags[index].Names[0] == canonical {
			return &cli.Flags[index]
		}
	}
	return nil
}

// dynamicKindForFlag returns the offline completion kind ("conversations", "runs", "models") for a value flag, or "".
func dynamicKindForFlag(canonical, commandName string) string {
	switch canonical {
	case "--conversation":
		return "conversations"
	case "--run", "--until", "--expect":
		return "runs"
	case "--since":
		if commandName == "diff" {
			return "runs"
		}
	case "--model", "--subagent-model":
		return "models"
	}
	return ""
}

// bashCompletion renders the bash completion script with per-subcommand flags and offline dynamic completions via uio __complete.
func bashCompletion(commands []command) string {
	data := gatherCompletions(commands)
	var builder strings.Builder
	builder.WriteString(`# Generated from the command table by "go generate ./internal/app"; edit the table, not this file.
# Completions stay offline and never invoke the agent or contact a provider.
_uio_complete() {
  local cur prev cmd candidate i words dynamic
  cur=${COMP_WORDS[COMP_CWORD]}
  prev=${COMP_WORDS[COMP_CWORD-1]}
  cmd=${COMP_WORDS[1]}
  for ((i=1; i<COMP_CWORD; i++)); do
    if [[ ${COMP_WORDS[i]} == -- ]]; then
      COMPREPLY=()
      if [[ $cmd == undo || $cmd == redo || $cmd == diff ]]; then
        while IFS= read -r candidate; do COMPREPLY+=("$candidate"); done < <(compgen -f -- "$cur")
      fi
      return
    fi
  done
  case "$prev" in
`)
	var free []string
	for _, cliFlag := range cli.Flags {
		if cliFlag.Value == "" || cliFlag.OptionalValue {
			continue
		}
		pattern := strings.Join(cliFlag.Names, "|")
		kind := dynamicKindForFlag(cliFlag.Names[0], "")
		switch {
		case cliFlag.Names[0] == "--since":
			builder.WriteString("    --since)\n      if [[ $cmd == diff ]]; then\n        COMPREPLY=($(compgen -W \"$(uio __complete runs 2>/dev/null)\" -- \"$cur\"))\n      else\n        COMPREPLY=()\n      fi\n      return ;;\n")
		case kind != "":
			fmt.Fprintf(&builder, "    %s) COMPREPLY=($(compgen -W \"$(uio __complete %s 2>/dev/null)\" -- \"$cur\")); return ;;\n", pattern, kind)
		case len(cliFlag.Choices) > 0:
			fmt.Fprintf(&builder, "    %s) COMPREPLY=($(compgen -W '%s' -- \"$cur\")); return ;;\n", pattern, words(cliFlag.Choices))
		case cliFlag.Path != "":
			option := "-f"
			if cliFlag.Path == "directory" {
				option = "-d"
			}
			fmt.Fprintf(&builder, "    %s)\n      COMPREPLY=()\n      while IFS= read -r candidate; do COMPREPLY+=(\"$candidate\"); done < <(compgen %s -- \"$cur\")\n      return ;;\n", pattern, option)
		default:
			free = append(free, cliFlag.Names...)
		}
	}
	if len(free) > 0 {
		fmt.Fprintf(&builder, "    %s) COMPREPLY=(); return ;;\n", strings.Join(free, "|"))
	}
	builder.WriteString("    get|set|unset) if [[ $cmd == settings ]]; then COMPREPLY=($(compgen -W \"$(uio __complete settings 2>/dev/null)\" -- \"$cur\")); return; fi ;;\n")
	builder.WriteString("  esac\n  if ((COMP_CWORD == 1)); then\n")
	fmt.Fprintf(&builder, "    words='%s --help --version %s'\n", words(data.commands), words(data.words["prompt"]))
	builder.WriteString("  else\n    case \"$cmd\" in\n")
	for _, name := range data.commands {
		switch name {
		case "continue", "delete":
			fmt.Fprintf(&builder, "      %s)\n        if [[ $cur == -* ]]; then\n          words='%s'\n        else\n          dynamic=$(uio __complete conversations 2>/dev/null)\n          words='%s '\"$dynamic\"\n        fi ;;\n", name, words(data.flags[name]), words(data.words[name]))
		case "history":
			fmt.Fprintf(&builder, "      %s)\n        if [[ $cur == -* ]]; then\n          words='%s'\n        else\n          dynamic=$(uio __complete conversations 2>/dev/null)\n          words=\"$dynamic\"\n        fi ;;\n", name, words(data.flags[name]))
		default:
			fmt.Fprintf(&builder, "      %s) words='%s' ;;\n", name, words(data.words[name]))
		}
	}
	fmt.Fprintf(&builder, "      *) words='%s' ;;\n    esac\n  fi\n", words(data.words["prompt"]))
	builder.WriteString("  COMPREPLY=($(compgen -W \"$words\" -- \"$cur\"))\n}\ncomplete -F _uio_complete uio\n")
	return builder.String()
}

// zshFlagSpecs renders the _arguments option specifications for one command's accepted flags.
func zshFlagSpecs(commandName string, accepted []string) string {
	var builder strings.Builder
	for _, canonical := range accepted {
		cliFlag := flagByName(canonical)
		if cliFlag == nil {
			continue
		}
		value := ""
		kind := dynamicKindForFlag(canonical, commandName)
		switch {
		case cliFlag.OptionalValue:
			// An optional inline value completes as a bare flag without consuming the next argument.
			value = ""
		case kind != "":
			value = fmt.Sprintf(":%s:_uio_complete_%s", strings.ToLower(cliFlag.Value), kind)
		case len(cliFlag.Choices) > 0:
			value = fmt.Sprintf(":%s:(%s)", strings.ToLower(cliFlag.Value), words(cliFlag.Choices))
		case cliFlag.Path == "file":
			value = ":file:_files"
		case cliFlag.Path == "directory":
			value = ":directory:_files -/"
		case cliFlag.Value != "":
			value = ":" + strings.ToLower(cliFlag.Value) + ":"
		}
		repeat := ""
		if canonical == "--file" || canonical == "--set" {
			repeat = "*"
		}
		for _, name := range cliFlag.Names {
			fmt.Fprintf(&builder, "        %s \\\n", zshQuote(repeat+name+"["+cliFlag.Help+"]"+value))
		}
	}
	return builder.String()
}

// zshCompletionBody renders the zsh completion helper functions and _uio dispatcher without the #compdef header, so both completions/_uio and uio init zsh share one definition.
func zshCompletionBody(commands []command) string {
	data := gatherCompletions(commands)
	var builder strings.Builder
	builder.WriteString(`_uio_complete_conversations() {
  local -a items
  items=(${(f)"$(uio __complete conversations 2>/dev/null)"})
  (( $#items )) && compadd -a items
}
_uio_complete_runs() {
  local -a items
  items=(${(f)"$(uio __complete runs 2>/dev/null)"})
  (( $#items )) && compadd -a items
}
_uio_complete_settings() {
  local -a items
  items=(${(f)"$(uio __complete settings 2>/dev/null)"})
  (( $#items )) && compadd -a items
}
_uio_complete_models() {
  local -a items
  items=(${(f)"$(uio __complete models 2>/dev/null)"})
  (( $#items )) && compadd -a items
}
_uio() {
  local state line
  local -a commands
  commands=(
`)
	for _, candidate := range commands {
		if candidate.Implicit || candidate.Hidden {
			continue
		}
		for _, name := range append([]string{candidate.Name}, candidate.Aliases...) {
			fmt.Fprintf(&builder, "    %s\n", zshQuote(name+":"+candidate.Summary))
		}
	}
	builder.WriteString(`  )
  if (( CURRENT > 2 )) && [[ $words[2] == (undo|redo|diff) ]] && (( ${words[(i)--]} < CURRENT )); then
    _files
    return
  fi
  if (( CURRENT == 2 )) || [[ $words[2] == -* ]]; then
    _arguments -C \
      '--help[show usage]' \
      '-h[show usage]' \
      '--version[show the version]' \
`)
	builder.WriteString(zshFlagSpecs("prompt", data.flags["prompt"]))
	builder.WriteString(`      '1:command:->cmd' \
      '*:prompt:'
    if [[ $state == cmd ]]; then
      _describe -t commands 'uio command' commands
    fi
    return
  fi
  local subcmd=$words[2]
  shift words
  (( CURRENT-- ))
  case "$subcmd" in
`)
	for _, candidate := range commands {
		if candidate.Implicit || candidate.Hidden {
			continue
		}
		names := append([]string{candidate.Name}, candidate.Aliases...)
		fmt.Fprintf(&builder, "    %s)\n      _arguments \\\n", strings.Join(names, "|"))
		builder.WriteString("        '--help[show usage]' \\\n        '-h[show usage]' \\\n")
		builder.WriteString(zshFlagSpecs(candidate.Name, data.flags[candidate.Name]))
		switch candidate.Name {
		case "continue":
			builder.WriteString("        '1:conversation:_uio_complete_conversations'\n")
		case "delete":
			builder.WriteString("        '1:conversation:_uio_complete_conversations'\n")
		case "history":
			builder.WriteString("        '*:conversation:_uio_complete_conversations'\n")
		case "settings":
			builder.WriteString("        '1:action:(describe get set unset)' \\\n        '2:key:_uio_complete_settings'\n")
		default:
			var positional []string
			for _, word := range data.words[candidate.Name] {
				if !strings.HasPrefix(word, "-") || word == "-" {
					positional = append(positional, word)
				}
			}
			if len(positional) > 0 {
				fmt.Fprintf(&builder, "        '*:argument:(%s)'\n", words(positional))
			} else {
				builder.WriteString("        '*:argument:'\n")
			}
		}
		builder.WriteString("      ;;\n")
	}
	builder.WriteString("  esac\n}\n")
	return builder.String()
}

// zshCompletion renders completions/_uio for zsh fpath autoloading.
func zshCompletion(commands []command) string {
	return "#compdef uio\n# Generated from the command table by \"go generate ./internal/app\"; edit the table, not this file.\n# Completions stay offline and never invoke the agent or contact a provider.\n" + zshCompletionBody(commands) + "_uio \"$@\"\n"
}

// fishCompletion renders the fish completion script with per-subcommand flags and offline dynamic completions via uio __complete.
func fishCompletion(commands []command) string {
	data := gatherCompletions(commands)
	var builder strings.Builder
	builder.WriteString("# Generated from the command table by \"go generate ./internal/app\"; edit the table, not this file.\n# Completion stays local and never invokes the agent or contacts a provider.\ncomplete -c uio -f\n")
	allSubcommands := words(data.commands)
	fmt.Fprintf(&builder, "set -l __uio_subcommands %s\n", allSubcommands)
	builder.WriteString("complete -c uio -n '__fish_seen_subcommand_from undo redo diff; and contains -- -- (commandline -opc)' -F\n")
	for _, candidate := range commands {
		if candidate.Implicit || candidate.Hidden {
			continue
		}
		for _, name := range append([]string{candidate.Name}, candidate.Aliases...) {
			fmt.Fprintf(&builder, "complete -c uio -n 'not __fish_seen_subcommand_from $__uio_subcommands' -a '%s' -d %s\n", name, fishQuote(candidate.Summary))
		}
	}
	for _, name := range data.commands {
		var values []string
		for _, word := range data.words[name] {
			if !strings.HasPrefix(word, "-") || word == "-" {
				values = append(values, word)
			}
		}
		if len(values) > 0 {
			fmt.Fprintf(&builder, "complete -c uio -n '__fish_seen_subcommand_from %s' -a '%s'\n", name, words(values))
		}
	}
	builder.WriteString("complete -c uio -n '__fish_seen_subcommand_from continue delete' -a '(uio __complete conversations 2>/dev/null)'\n")
	builder.WriteString("complete -c uio -n '__fish_seen_subcommand_from history; and contains -- --runs (commandline -opc)' -a '(uio __complete conversations 2>/dev/null)'\n")
	builder.WriteString("complete -c uio -n '__fish_seen_subcommand_from settings; and __fish_seen_subcommand_from get set unset' -a '(uio __complete settings 2>/dev/null)'\n")

	// Emit each flag scoped to the exact subcommands (or top-level prompt) that accept it.
	for _, cliFlag := range cli.Flags {
		canonical := cliFlag.Names[0]
		if canonical == "--help" {
			builder.WriteString("complete -c uio -l help -s h -d " + fishQuote(cliFlag.Help) + "\n")
			continue
		}
		if canonical == "--version" {
			builder.WriteString("complete -c uio -n 'not __fish_seen_subcommand_from $__uio_subcommands' -l version -d " + fishQuote(cliFlag.Help) + "\n")
			continue
		}
		var subcommands []string
		for _, name := range data.commands {
			if slices.Contains(data.flags[name], canonical) {
				subcommands = append(subcommands, name)
			}
		}
		promptAccepts := slices.Contains(data.flags["prompt"], canonical)
		emitFlag := func(condition, commandContext string) {
			line := "complete -c uio"
			if condition != "" {
				line += " -n " + fishQuote(condition)
			}
			if strings.HasPrefix(canonical, "--") {
				line += " -l " + strings.TrimPrefix(canonical, "--")
				for _, short := range cliFlag.Names[1:] {
					line += " -s " + strings.TrimPrefix(short, "-")
				}
			} else {
				line += " -s " + strings.TrimPrefix(canonical, "-")
			}
			kind := dynamicKindForFlag(canonical, commandContext)
			switch {
			case cliFlag.OptionalValue:
				// Bare --wait takes no separate argument token.
			case kind != "":
				line += " -r -a '(uio __complete " + kind + " 2>/dev/null)'"
			case len(cliFlag.Choices) > 0:
				line += " -r -a '" + words(cliFlag.Choices) + "'"
			case cliFlag.Path == "file":
				line += " -r -F"
			case cliFlag.Path == "directory":
				line += " -r -a '(__fish_complete_directories)'"
			case cliFlag.Value != "":
				line += " -r"
			}
			builder.WriteString(line + " -d " + fishQuote(cliFlag.Help) + "\n")
		}
		if canonical == "--since" {
			emitFlag("__fish_seen_subcommand_from diff", "diff")
			emitFlag("__fish_seen_subcommand_from usage", "usage")
			continue
		}
		if promptAccepts {
			emitFlag("not __fish_seen_subcommand_from $__uio_subcommands", "prompt")
		}
		if len(subcommands) > 0 {
			emitFlag("__fish_seen_subcommand_from "+words(subcommands), "")
		}
	}
	return builder.String()
}

// fishQuote single-quotes text for fish, where a backslash escapes a quote inside quotes.
func fishQuote(text string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(text) + "'"
}

// zshQuote single-quotes text for zsh, which cannot escape inside single quotes, so a quote closes the string, adds an escaped quote and reopens it.
func zshQuote(text string) string { return "'" + strings.ReplaceAll(text, "'", `'\''`) + "'" }

// initScript returns the shell profile integration snippet for "uio init zsh|bash|fish", providing both the zero-fork uio_prompt helper (reading the per-PID cache file in pure shell, falling back to uio __prompt when UIO_SHELL_KEY is set) and per-subcommand completions.
func initScript(shell string, commands []command) string {
	switch shell {
	case "zsh":
		return "# uio shell integration for zsh; add `eval \"$(uio init zsh)\"` to ~/.zshrc\n" +
			"uio_prompt() {\n" +
			"  if [[ -n \"$UIO_SHELL_KEY\" ]]; then\n" +
			"    command uio __prompt 2>/dev/null\n" +
			"    return\n" +
			"  fi\n" +
			"  local dir=\"${UIO_DATA_DIR:-}\"\n" +
			"  if [[ -z \"$dir\" ]]; then\n" +
			"    dir=\"$HOME/Library/Application Support/uio\"\n" +
			"  fi\n" +
			"  local file=\"$dir/prompts/pid-$$.txt\"\n" +
			"  if [[ -r \"$file\" ]]; then\n" +
			"    local label\n" +
			"    IFS= read -r label < \"$file\"\n" +
			"    [[ -n \"$label\" ]] && printf '%s\\n' \"$label\"\n" +
			"  fi\n" +
			"}\n" +
			zshCompletionBody(commands) +
			"if (( $+functions[compdef] )); then\n  compdef _uio uio\nfi\n"
	case "bash":
		return "# uio shell integration for bash; add `eval \"$(uio init bash)\"` to ~/.bashrc\n" +
			"uio_prompt() {\n" +
			"  if [ -n \"${UIO_SHELL_KEY:-}\" ]; then\n" +
			"    command uio __prompt 2>/dev/null\n" +
			"    return\n" +
			"  fi\n" +
			"  local dir=\"${UIO_DATA_DIR:-}\"\n" +
			"  if [ -z \"$dir\" ]; then\n" +
			"    dir=\"$HOME/Library/Application Support/uio\"\n" +
			"  fi\n" +
			"  local file=\"$dir/prompts/pid-$$.txt\"\n" +
			"  if [ -r \"$file\" ]; then\n" +
			"    local label\n" +
			"    IFS= read -r label < \"$file\"\n" +
			"    [ -n \"$label\" ] && printf '%s\\n' \"$label\"\n" +
			"  fi\n" +
			"}\n" +
			bashCompletion(commands)
	case "fish":
		return "# uio shell integration for fish; add `uio init fish | source` to ~/.config/fish/config.fish\n" +
			"function uio_prompt\n" +
			"  if set -q UIO_SHELL_KEY; and test -n \"$UIO_SHELL_KEY\"\n" +
			"    command uio __prompt 2>/dev/null\n" +
			"    return\n" +
			"  end\n" +
			"  set -l dir \"$UIO_DATA_DIR\"\n" +
			"  if test -z \"$dir\"\n" +
			"    if test -d \"$HOME/Library/Application Support\"\n" +
			"      set dir \"$HOME/Library/Application Support/uio\"\n" +
			"    else if set -q XDG_DATA_HOME; and test -n \"$XDG_DATA_HOME\"\n" +
			"      set dir \"$XDG_DATA_HOME/uio\"\n" +
			"    else\n" +
			"      set dir \"$HOME/.local/share/uio\"\n" +
			"    end\n" +
			"  end\n" +
			"  set -l file \"$dir/prompts/pid-$fish_pid.txt\"\n" +
			"  if test -r \"$file\"\n" +
			"    read -l label < \"$file\"\n" +
			"    if test -n \"$label\"\n" +
			"      printf '%s\\n' \"$label\"\n" +
			"    end\n" +
			"  end\n" +
			"end\n" +
			fishCompletion(commands)
	default:
		return ""
	}
}

// runFastPrompt implements the hidden "uio __prompt" fast path for shell prompts. It opens uio.db read-only directly without loading settings or models and executes one indexed query, printing the attached conversation's name or short ID, or nothing when unattached.
func runFastPrompt() int {
	directory, err := dataDirectory()
	if err != nil {
		return 0
	}
	routing, err := procinfo.ProbeRouting()
	if err != nil || routing.Route.Key == "" {
		return 0
	}
	if label := store.FastAttachedLabel(directory, routing.Route.Key); label != "" {
		_, _ = io.WriteString(os.Stdout, label+"\n")
	}
	return 0
}

// runComplete implements the hidden offline "uio __complete KIND" helper for shell completions, printing one candidate per line without touching the network or modifying storage.
func runComplete(arguments []string) int {
	if len(arguments) == 0 {
		return 0
	}
	switch arguments[0] {
	case "conversations":
		completeConversations(os.Stdout)
	case "runs":
		completeRuns(os.Stdout)
	case "settings":
		for _, entry := range models.Registry(defaultCatalog()) {
			if !catalogKey(entry.Key) {
				_, _ = io.WriteString(os.Stdout, entry.Key+"\n")
			}
		}
	case "models":
		completeModels(os.Stdout)
	}
	return 0
}

// completeConversations prints live non-subagent conversation names (or short IDs when unnamed), newest active first, read-only.
func completeConversations(writer io.Writer) {
	directory, err := dataDirectory()
	if err != nil {
		return
	}
	conversationStore, err := store.OpenRead(context.Background(), directory, storeOptions(nil, store.Prompt{}))
	if err != nil {
		return
	}
	defer func() { _ = conversationStore.Close() }()
	conversations, err := conversationStore.List(context.Background())
	if err != nil {
		return
	}
	ids := make([]string, 0, len(conversations))
	for _, conversation := range conversations {
		ids = append(ids, conversation.ID)
	}
	count := 0
	for _, conversation := range conversations {
		if conversation.Origin == "subagent" {
			continue
		}
		candidate := conversation.Name
		if candidate == "" {
			candidate = store.ShortPrefix(conversation.ID, ids...)
		}
		if candidate != "" && !strings.ContainsAny(candidate, " \t\r\n") {
			_, _ = io.WriteString(writer, candidate+"\n")
			count++
			if count >= 50 {
				break
			}
		}
	}
}

// completeRuns prints up to 50 recent run IDs from local storage read-only.
func completeRuns(writer io.Writer) {
	directory, err := dataDirectory()
	if err != nil {
		return
	}
	ids := store.RecentRunIDs(directory, 50)
	for _, id := range ids {
		_, _ = io.WriteString(writer, store.ShortPrefix(id, ids...)+"\n")
	}
}

// completeModels prints built-in, configured and cached provider model IDs completely offline without network access.
func completeModels(writer io.Writer) {
	loaded, err := config.Load()
	if err != nil {
		loaded = config.Loaded{Settings: config.Defaults()}
	}
	catalog, err := models.Load(loaded)
	if err != nil {
		catalog = defaultCatalog()
	}
	_ = catalog.LoadAllModels()
	seen := map[string]bool{}
	var ids []string
	for id := range catalog.Models {
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	for provider := range catalog.Providers {
		for _, modelID := range catalog.ListedModels(provider) {
			full := provider + "/" + modelID
			if !seen[full] {
				seen[full] = true
				ids = append(ids, full)
			}
		}
	}
	slices.Sort(ids)
	for _, id := range ids {
		_, _ = io.WriteString(writer, id+"\n")
	}
}
