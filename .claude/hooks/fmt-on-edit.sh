#!/bin/sh
# PostToolUse: format an edited .go file for `mise run vet`'s fmt check. gofmt exits 2 on a syntax
# error, which golangci-lint fmt only warns about, and strips the CRLF Write leaves on Windows, even
# in a file gofumpt skips as generated. Then gofumpt alone: goimports would drop an import nothing
# uses yet, between two edits. gofumpt takes the Go version from the go.mod above the current folder.
file=$(jq -j '.tool_input.file_path // empty')
[ -n "$file" ] || { echo 'fmt-on-edit: could not read file_path. If jq is missing, install it and restart Claude Code from a shell that has it on PATH.' >&2; exit 2; }
case "$file" in
  *.go) ;;
  *) exit 0 ;;
esac
gofmt -w "$file" || exit 2
command -v golangci-lint >/dev/null 2>&1 || { echo 'fmt-on-edit: golangci-lint is not on PATH. Run `mise install`, then restart Claude Code from a shell where mise is activated.' >&2; exit 2; }
out=$(cd "$(dirname "$file")" && golangci-lint fmt --no-config -E gofumpt "$file" 2>&1) || { printf '%s\n' "$out" >&2; exit 2; }
case "$out" in *level=warning* | *level=error*) printf '%s\n' "$out" >&2; exit 2 ;; esac
