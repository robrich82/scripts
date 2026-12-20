# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Language
All code in this project should be written in Go where possible.

## Git Commits
After making any code changes, always create a git commit. Use a concise, conventional-commits-style message that reflects the change, with no `Co-Authored-By` trailer. Fix any issues reported by `mise run vet` or `mise run vet-linux` before committing.

## README
When adding a new tool, changing a tool's commands/flags/config, or adding new functionality, update README.md to reflect the change. `/finish` runs the `readme-drift-checker` agent to catch what was missed.

## Build, Test & Lint
Use the `/build`, `/check`, and `/finish` skills for these workflows. Never invoke `go build` directly — always use `mise run build`.
In a worktree, run `mise run` and these skills from the worktree directory, and give `twin-port-checker` and `security-guard-checker` the worktree path. From the main checkout they build, test and diff `main` instead.

The tasks are declared in `mise.toml`. Each is a pair of scripts in `tasks/`: `<name>.sh` runs under `sh` on macOS and Linux, and `<name>.ps1` under `pwsh` on Windows, whatever shell `mise run` is typed in. Make every change to both. Every task but `clean`, `openapi` and `tmdb-openapi` takes module directory names and defaults to all of them.

The repo is a mise monorepo: the root `mise.toml` lists each module, plus `.github/renovate-validator` (so a root `mise lock` keeps its Node and pnpm), under `[monorepo].config_roots`, and each module's own `mise.toml` declares `[deps.go]` and includes `tasks/module.toml`. Inside a module, a bare task name means that module's task, so `mise run test` in `mkv-movie/` runs `mise run //:test mkv-movie`; reach a root task from there as `//:<task>`.

- `mise deps --monorepo` — `go mod download` in each module whose `go.mod`/`go.sum` changed. Run it in a fresh worktree.

- `mise run build [module...]` — build to `dist/<module>` (`dist/<module>.exe` on Windows).
- `mise run vet [module...]` — `go vet`, `go mod tidy -diff`, `golangci-lint run` and `golangci-lint fmt --diff` per module, for the Windows build on every OS (fails on unformatted files or an untidy `go.mod`/`go.sum`). The linters and formatters are configured in `.golangci.yml` and pinned in `mise.toml`; `mise install` provides them. Suppress a finding with `//nolint:<linter> // reason`, not staticcheck's `//lint:ignore`.
- `mise run vet-linux [module...]` — `GOOS=linux go vet ./...` and `GOOS=linux golangci-lint run ./...` per module, to type-check and lint the non-Windows stubs.
- `mise run test [module...]` — `go test ./...` per module.
- `mise run vuln [module...]` — `govulncheck` per module (needs network).
- `mise run clean` — delete `dist/`.
- `mise run openapi` — refresh `openapi.json` from the Plex docs page (needs network).
- `mise run tmdb-openapi` — fetch the gitignored `tmdb-openapi.json` for the `tmdb-api` skill (needs network).
- Single test while iterating: `cd <tool> && go test -run TestName ./...` — still run `mise run test` before committing.

CI (`.github/workflows/ci.yml`) runs one job per changed module on each of `windows-2025` and `ubuntu-26.04`. Each job runs `mise run vet`, `vet-linux`, `test` and `vuln` for its module, through the `.ps1` scripts on Windows and the `.sh` ones on Linux; `vuln` only fails the weekly run. A `hooks` job runs `.claude/hooks/test.sh` on both, and a `renovate-config` job checks `renovate.json` with the validator locked in `.github/renovate-validator/`. The `changes` job's `case` decides what each path outside a module runs, and a path it doesn't name runs everything, so add a new path that no job reads to its run-nothing list. Require `gate`, not the per-module, `hooks` or `renovate-config` jobs: a skipped matrix job's name never appears, so its check never reports, and a skipped job counts as passing, even one skipped because `changes` failed. Shared job setup lives in `.github/actions/setup`.

Hooks in `.claude/settings.json`, in sessions started at the repo root:
- Run `gofmt -w`, then gofumpt, on every edited `.go` file. Not goimports, which would drop an import nothing uses yet: `vet` checks imports, and `golangci-lint fmt` in the module fixes them.
- After an edit to a `.go` file that both mkv-movie and mkv-tvshow have, name the twin copy.
- Block direct `go build`. This is best-effort: `sh -c "go build"`, a quoted `"go" build` and `$cmd build` get through.
- Before an `Edit`/`Write` to an existing file under `%APPDATA%\<tool>\` (or its `configs/<tool>` junction), copy it to `%LOCALAPPDATA%\claude-config-backups\<tool>\<path>.<UTC stamp>`. Per file it keeps the oldest copy and the newest 20, and skips a copy when nothing changed. Shell writes skip this.
- All but the `Read` hook need `jq` on PATH. Without it every Bash, PowerShell, Edit and Write call is refused until Claude Code restarts from a shell that has it.
- Refuse `Read` of this repo's `openapi.json` and `tmdb-openapi.json`; use the `plex-api` and `tmdb-api` skills.
- After changing a hook, run `sh .claude/hooks/test.sh` from the repo root.

## Architecture

Six independent tools, each its own Go module (`package main`) with its own `go.mod` — there is no shared library module. Consequences:

- **mkv-movie and mkv-tvshow duplicate a lot of code** (`rating.go`, `rating_cache.go`, `classification.go`, `set_rating.go`, `reset_rating.go`, `plex*.go` multi-account logic, `filetime*.go`, `appdir.go`). The copies have drifted; a bug fix in one usually needs porting to the other.
- **Other code is shared across tools, not just the twins**: `--clean` pruning, offline-drive detection and walk/stat error handling recur, and bugs in them have been fixed one tool at a time. Run the `twin-port-checker` agent after changing any tool; it checks both the twins and these shared shapes.
- The mise tasks find modules by their `go.mod`; only `mise deps` and the module-level tasks need the module's own `mise.toml` and its `config_roots` entry. `/new-tool <name> <purpose>` scaffolds the module and covers those, the README, this file and the `configs/` junction.

Common shape of each tool:

- `main.go` parses flags; one-shot modes (`--clean`, `--reset-rating`, `--set-rating`, …) run and return before the main processing path.
- Every side effect — `mkvmerge`/`mkvpropedit`/`mkvextract`/`magick` subprocesses, TMDB and Plex HTTP clients, stdin prompts, file timestamps — sits behind an interface (`MKVEditor`, `TMDBClient`, `PlexClient`, `Prompter`, `FileTimer`, `Checker`, `LocalDetector`, …) so tests substitute fakes and use `t.TempDir()` for the filesystem.
- Config, caches and state live in `%APPDATA%\<tool>\` (`$XDG_CONFIG_HOME/<tool>/` elsewhere). `configs/` in the repo holds gitignored junctions to those dirs for viewing real config.
- Platform-specific code uses `//go:build windows` / `!windows` file pairs (Windows file creation time, process detection in sw-update).
- Security guards that new code must keep using, since a missing call fails silently. The `security-guard-checker` agent checks a diff against this list, and `/finish` runs it:
  - sw-update: checker and asset URLs pass `requireHTTPS` (`checker.go`), downloads go through `getDownload`'s https check, and every HTTP client gets `httpsOnlyRedirect` (via `NewChecker` or the downloader's client). Every remote file name passes `checkAssetName` (`downloader.go`), and archive entries are written only through `writeEntry` (`archive.go`).
  - Plex and TMDB: the Plex token goes in the `X-Plex-Token` header, never the URL, on a client from `newPlexHTTPClient`; mkv-tvshow's and mkv-movie's plex.tv clients (`newPlexTVClient`) also refuse every redirect in their transport (`refuseRedirects`), before the client reads the Location, and name the target only through `queryless`. TMDB errors pass through `redactAPIKey`.
  - mkv-movie and mkv-tvshow `--clear-history`: a server-sent history key reaches a DELETE only through `DeleteHistory`, which refuses any key `validHistoryKey` (`plex_history.go`) doesn't accept as `/status/sessions/history/<number>`.
  - cbz-fix: pages reach `magick` on stdin, with the coder chosen by `imageCoder`'s allowlist, never as a filename.

Cross-tool coupling: mkv-audit's track trimming reads `manual_data.json` from `%APPDATA%\mkv-tvshow\` or `%APPDATA%\mkv-movie\` (by library `type`) to know which audio languages each Plex account uses. Changing that file's `language`/`alt-language`/`alt2-language` keys affects both tools. mkv-audit also reads mkv-movie's `movie_rating_cache.json` (`tmdb_ids`, `files`, legacy `meta_applied`) and writes its `tmdb_ids` and `files`, keeping the other keys as they are; `movieCacheShape` in `mkv-audit/sibling_cache.go` mirrors the type of every field in mkv-movie's `movieRatingCacheData`, so mkv-audit refuses a cache exactly when mkv-movie would. It reads and writes mkv-tvshow's `show_cache.json` too. Changing either tool's cache format affects mkv-audit.

Environment: `TMDB_API_KEY` (mkv-movie, mkv-tvshow; optional for mkv-audit), `PLEX_URL`, `PLEX_TOKEN` (optional Plex integration in mkv-movie, mkv-tvshow, mkv-music), `PLEX_ALT_TOKEN`, `PLEX_ALT2_TOKEN` (mkv-movie/mkv-tvshow: only per-account stream/language prefs use these), `GITHUB_PERSONAL_ACCESS_TOKEN` (sw-update rate limit).

## Plex API
The Plex API OpenAPI spec is at `openapi.json` in the repo root. Refer to it through the `plex-api` skill when working with Plex API endpoints, request/response shapes, or authentication. `.github/workflows/plex-openapi.yml` runs `mise run openapi` weekly and opens a PR when the spec changes.

## TMDB API
Use the `tmdb-api` skill for TMDB endpoints, parameters and response fields. It fetches TMDB's OpenAPI spec to the gitignored `tmdb-openapi.json` when that is missing or over 30 days old.

## Renovate
The hosted Mend app runs `renovate.json`, and the `renovate-approve` app approves its PRs, which satisfies `main`'s one-review rule. CI's `renovate-config` job runs the pinned `renovate-config-validator --strict` when `renovate.json` or the validator's package changes, under `gate`. Renovate config gotchas are in the global CLAUDE.md.
