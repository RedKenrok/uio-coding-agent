#!/bin/sh
# Writes the release notes of a tag to standard output: the subject of every commit since the previous tag, which already describes a user-visible change in a plain sentence, and a notice first when the database schema changed. Run it from the repository root with the tag checked out and every earlier tag fetched.
set -eu
uio_tag=${1:?pass the tag, such as v0.2.0}
# A final release lists everything since the previous final release; a prerelease lists what changed since the tag before it, whatever kind.
case "$uio_tag" in
  *-*) uio_previous=$(git describe --tags --abbrev=0 --match 'v*' "$uio_tag^" 2>/dev/null || true) ;;
  *) uio_previous=$(git describe --tags --abbrev=0 --match 'v*' --exclude 'v*-*' "$uio_tag^" 2>/dev/null || true) ;;
esac
uio_schema_info=$(go run ./tools/schemainfo)
uio_schema=${uio_schema_info% *}
uio_reader=${uio_schema_info#* }
if [ -z "$uio_previous" ]; then
  guide_url="https://github.com/RedKenrok/uio-coding-agent/blob/$uio_tag/docs"
  case "$uio_tag" in
    *-*) installation='This is a prerelease. Download the archive for your system below.' ;;
    *) installation='Download the archive below, or install with Homebrew: run `brew tap RedKenrok/tap`, then `brew trust --formula RedKenrok/tap/uio`, then `brew install RedKenrok/tap/uio`.' ;;
  esac
  cat <<EOF
uio is a coding agent for the command line. It explains code, changes files and runs tests with Bash commands in a sandbox, and keeps a conversation per shell session. This is its first release, for Macs with Apple silicon and macOS 26 (Tahoe) or later.

$installation Follow the [installation guide]($guide_url/installation.md) to verify your download.

**Databases from earlier builds.** uio can open databases with schema 32. For older databases, stop all runs and [make a backup]($guide_url/data-and-recovery.md#backups-and-restore) first. uio refuses these databases and prints a command to remove the database files. Removal deletes conversations, trust decisions and usage history. It keeps settings files and ChatGPT sign-in.
EOF
  exit 0
fi
uio_previous_schema=$(git show "$uio_previous:internal/buildinfo/buildinfo.go" | sed -n 's/^const Schema = \([0-9][0-9]*\)$/\1/p')
if [ -n "$uio_previous_schema" ] && [ "$uio_previous_schema" != "$uio_schema" ]; then
  if [ "$uio_reader" -le "$uio_previous_schema" ]; then
    uio_back="$uio_previous can still open the upgraded database."
  else
    uio_back="$uio_previous cannot open the upgraded database; to go back, restore the copy as docs/data-and-recovery.md describes."
  fi
  printf '**Database upgrade.** The first command after installing this version upgrades the database from schema %s to %s and keeps a copy of the old one in the data folder. %s\n\n' "$uio_previous_schema" "$uio_schema" "$uio_back"
fi
printf 'Changes since %s:\n\n' "$uio_previous"
git log --no-merges --format='- %s' "$uio_previous..$uio_tag"
