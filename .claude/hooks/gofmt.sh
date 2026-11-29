#!/usr/bin/env bash
# PostToolUse (Edit|Write): format and fix imports in the Go file Claude just changed,
# and remember it so the Stop hook checks only the files this session touched.
set -euo pipefail

input=$(cat)
f=$(jq -r '.tool_response.filePath // .tool_input.file_path // empty' <<<"$input")
[[ "$f" == *.go && -f "$f" ]] || exit 0

session=$(jq -r '.session_id // "none"' <<<"$input")
echo "$f" >>"${TMPDIR:-/tmp}/agentd-claude-edits-$session"

if command -v golangci-lint >/dev/null; then
  golangci-lint fmt "$f"
else
  gofmt -w "$f"
fi
