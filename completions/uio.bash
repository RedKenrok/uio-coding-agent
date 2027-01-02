# Generated from the command table by "go generate ./internal/app"; edit the table, not this file.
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
    --conversation|-c) COMPREPLY=($(compgen -W "$(uio __complete conversations 2>/dev/null)" -- "$cur")); return ;;
    --edit-file)
      COMPREPLY=()
      while IFS= read -r candidate; do COMPREPLY+=("$candidate"); done < <(compgen -f -- "$cur")
      return ;;
    --file|-f)
      COMPREPLY=()
      while IFS= read -r candidate; do COMPREPLY+=("$candidate"); done < <(compgen -f -- "$cur")
      return ;;
    --model) COMPREPLY=($(compgen -W "$(uio __complete models 2>/dev/null)" -- "$cur")); return ;;
    --effort) COMPREPLY=($(compgen -W 'none minimal low medium high xhigh max' -- "$cur")); return ;;
    --subagent-model) COMPREPLY=($(compgen -W "$(uio __complete models 2>/dev/null)" -- "$cur")); return ;;
    --subagent-effort) COMPREPLY=($(compgen -W 'none minimal low medium high xhigh max' -- "$cur")); return ;;
    --schema)
      COMPREPLY=()
      while IFS= read -r candidate; do COMPREPLY+=("$candidate"); done < <(compgen -f -- "$cur")
      return ;;
    --output)
      COMPREPLY=()
      while IFS= read -r candidate; do COMPREPLY+=("$candidate"); done < <(compgen -f -- "$cur")
      return ;;
    --scope) COMPREPLY=($(compgen -W 'user project' -- "$cur")); return ;;
    --run) COMPREPLY=($(compgen -W "$(uio __complete runs 2>/dev/null)" -- "$cur")); return ;;
    --until) COMPREPLY=($(compgen -W "$(uio __complete runs 2>/dev/null)" -- "$cur")); return ;;
    --expect) COMPREPLY=($(compgen -W "$(uio __complete runs 2>/dev/null)" -- "$cur")); return ;;
    --forget-folder)
      COMPREPLY=()
      while IFS= read -r candidate; do COMPREPLY+=("$candidate"); done < <(compgen -d -- "$cur")
      return ;;
    --by) COMPREPLY=($(compgen -W 'day week month model project' -- "$cur")); return ;;
    --since)
      if [[ $cmd == diff ]]; then
        COMPREPLY=($(compgen -W "$(uio __complete runs 2>/dev/null)" -- "$cur"))
      else
        COMPREPLY=()
      fi
      return ;;
    --name|--set|--max-steps|--max-tokens|--timeout|--at|--port|--after|--limit|--older-than) COMPREPLY=(); return ;;
    get|set|unset) if [[ $cmd == settings ]]; then COMPREPLY=($(compgen -W "$(uio __complete settings 2>/dev/null)" -- "$cur")); return; fi ;;
  esac
  if ((COMP_CWORD == 1)); then
    words='status name clear continue list history last usage search fork retry compact undo diff redo rewind delete restore cleanup trust models settings doctor login logout init apply_patch help --help --version --verbose --quiet --new --name --conversation --trust --tools --set --network --edit --edit-file --file --no-stdin --references --model --effort --subagent-model --subagent-effort --schema --max-steps --max-tokens --timeout --wait --output --dry-run --json --json-stream'
  else
    case "$cmd" in
      status) words='--verbose --quiet --conversation --files --instructions --requests --refresh --json' ;;
      name) words='--verbose --quiet --conversation --json' ;;
      clear) words='--verbose --quiet --json' ;;
      continue)
        if [[ $cur == -* ]]; then
          words='--verbose --quiet --last --json'
        else
          dynamic=$(uio __complete conversations 2>/dev/null)
          words='- --verbose --quiet --last --json '"$dynamic"
        fi ;;
      list) words='--verbose --quiet --active --name --project --json' ;;
      history)
        if [[ $cur == -* ]]; then
          words='--verbose --quiet --conversation --events --runs --reasoning --settings --run --after --limit --json'
        else
          dynamic=$(uio __complete conversations 2>/dev/null)
          words="$dynamic"
        fi ;;
      last) words='--verbose --quiet --conversation --run --json' ;;
      usage) words='cache --verbose --quiet --by --since --json' ;;
      search) words='--verbose --quiet --conversation --project --commands --after --limit --json' ;;
      fork) words='--verbose --quiet --conversation --at --here --json' ;;
      retry) words='--verbose --quiet --conversation --repeat --expect --wait --output --trust --tools --set --network --max-steps --max-tokens --timeout --json --json-stream' ;;
      compact) words='--conversation --json' ;;
      undo) words='-- --verbose --quiet --conversation --run --dry-run --force --json' ;;
      diff) words='-- --verbose --quiet --conversation --run --all --since --until --stat --name-only -z --json' ;;
      redo) words='-- --verbose --quiet --conversation --run --dry-run --force --json' ;;
      rewind) words='--verbose --quiet --conversation --run --dry-run --force --json' ;;
      delete)
        if [[ $cur == -* ]]; then
          words='--verbose --quiet --purge --json'
        else
          dynamic=$(uio __complete conversations 2>/dev/null)
          words='--verbose --quiet --purge --json '"$dynamic"
        fi ;;
      restore) words='--verbose --quiet --json' ;;
      cleanup) words='--verbose --quiet --older-than --forget-folder --dry-run --json' ;;
      trust) words='list remove --verbose --quiet --json' ;;
      models) words='refresh anthropic chatgpt gemini openai openrouter --verbose --quiet --json' ;;
      settings) words='describe get set add remove unset --verbose --quiet --all --scope --conversation --json --tools --set --network --model --effort --subagent-model --subagent-effort --max-steps --max-tokens --timeout' ;;
      doctor) words='--json' ;;
      login) words='chatgpt --verbose --quiet --port --no-browser --json' ;;
      logout) words='chatgpt --verbose --quiet --json' ;;
      init) words='zsh bash fish' ;;
      apply_patch) words='' ;;
      help) words='prompt status name clear continue list history last usage search fork retry compact undo diff redo rewind delete restore cleanup trust models settings doctor login logout init apply_patch help version environment exit-codes files providers project permissions json' ;;
      *) words='--verbose --quiet --new --name --conversation --trust --tools --set --network --edit --edit-file --file --no-stdin --references --model --effort --subagent-model --subagent-effort --schema --max-steps --max-tokens --timeout --wait --output --dry-run --json --json-stream' ;;
    esac
  fi
  COMPREPLY=($(compgen -W "$words" -- "$cur"))
}
complete -F _uio_complete uio
