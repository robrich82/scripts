#!/bin/sh
# PostToolUse: format an edited .go file with .golangci.yml's formatters, which `mise run vet` checks.
# Write leaves CRLF on Windows, which they reject too. golangci-lint prefers a config in the current
# folder over one above the file, so run from the file's folder: a worktree's file gets its own config.
file=$(jq -j '.tool_input.file_path // empty')
[ -n "$file" ] || { echo 'fmt-on-edit: could not read file_path. If jq is missing, install it and restart Claude Code from a shell that has it on PATH.' >&2; exit 2; }
case "$file" in
  *.go) ;;
  *) exit 0 ;;
esac
command -v golangci-lint >/dev/null 2>&1 || { echo 'fmt-on-edit: golangci-lint is not on PATH. Run `mise install`, then restart Claude Code from a shell where mise is activated.' >&2; exit 2; }
cd "$(dirname "$file")" && golangci-lint fmt "$file" >&2 || exit 2
