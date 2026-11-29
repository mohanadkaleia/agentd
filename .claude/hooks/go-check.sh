#!/usr/bin/env bash
# Stop: before Claude finishes, check the Go packages it edited in this session
# (recorded by gofmt.sh). Other people's uncommitted work is not checked.
#   1. go build ./...        everything still compiles
#   2. go vet                the edited packages
#   3. golangci-lint         the edited packages, only issues new since HEAD
#   4. go test -race         the edited packages plus internal/archtest
# A failure is sent back to Claude (exit 2) so it fixes the code before stopping.
# After 3 blocked attempts in a row it lets Claude stop, so it can never loop forever.
#
# Each file is checked in its own git checkout, so an edit in a git worktree outside the
# project folder is checked there. A file that is in no checkout with a go.mod is skipped.
set -uo pipefail

input=$(cat)
session=$(jq -r '.session_id // "none"' <<<"$input")

edits="${TMPDIR:-/tmp}/agentd-claude-edits-$session"
counter="${TMPDIR:-/tmp}/agentd-go-check-$session"
[[ -s "$edits" ]] || exit 0

# One line per edited package: "<checkout root><TAB>./<package dir>".
targets=$(sort -u "$edits" | while read -r f; do
  [[ -f "$f" ]] || continue
  dir=$(dirname "$f")
  root=$(git -C "$dir" rev-parse --show-toplevel 2>/dev/null) || continue
  [[ -f "$root/go.mod" ]] || continue
  prefix=$(git -C "$dir" rev-parse --show-prefix 2>/dev/null) || continue
  printf '%s\t./%s\n' "$root" "${prefix%/}"
done | sort -u)
[[ -n "$targets" ]] || { rm -f "$edits"; exit 0; }

attempts=$(cat "$counter" 2>/dev/null || echo 0)
report=""
run() {
  local name=$1; shift
  local out
  if ! out=$("$@" 2>&1); then
    report+=$'\n'"### $name failed"$'\n'"$(tail -n 60 <<<"$out")"$'\n'
  fi
}

while read -r root; do
  cd "$root" || continue
  pkgs=$(awk -F'\t' -v r="$root" '$1 == r { print $2 }' <<<"$targets")
  arch=""
  [[ -d internal/archtest ]] && arch=./internal/archtest
  # shellcheck disable=SC2086
  {
    run "go build in $root" go build ./...
    run "go vet in $root" go vet $pkgs
    if command -v golangci-lint >/dev/null; then
      run "golangci-lint (new issues) in $root" golangci-lint run --new-from-rev=HEAD $pkgs
    fi
    run "go test -race in $root" go test -race -count=1 $pkgs $arch
  }
done < <(cut -f1 <<<"$targets" | sort -u)

if [[ -z "$report" ]]; then
  rm -f "$counter" "$edits"
  exit 0
fi

if (( attempts >= 3 )); then
  rm -f "$counter" "$edits"
  jq -n --arg r "$report" '{systemMessage: ("Go checks still failing after 3 attempts; stopping anyway." + $r)}'
  exit 0
fi

echo $((attempts + 1)) >"$counter"
echo "Go checks failed on packages you edited. Fix these before finishing (or explain why one is a false positive and add a //nolint with a reason):$report" >&2
exit 2
