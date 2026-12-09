# `isess` (`indexed-sessions`)

Index, full-text search, and sync coding-agent sessions from **Claude Code**, **Codex**, **Cursor** (IDE + Agent CLI), and **Antigravity (`agy`)** across computers into a local **SQLite + FTS5** database.

## Quick Start

```sh
go build -o isess ./cmd/isess

# Initialize config (optionally pointing at a synced folder such as iCloud Drive, Syncthing, or Dropbox)
./isess init --sync-folder "~/Library/Mobile Documents/com~apple~CloudDocs/indexed-sessions"

# Incrementally index local sessions across all 4 agents
./isess index

# Inspect status and detected agent stores
./isess status

# Full-text search across all machines (or --here for the current git repo)
./isess search "sqlite fts5" --agent claude --since 30d
./isess search "sync" --here

# Interactive fuzzy search with fzf
./isess search "auth" --fzf | fzf --delimiter='\t' --with-nth=2,3,4,5,6 --preview './isess show {1}'

# Browse recent sessions and inspect one (with optional slicing/filtering)
./isess list --here
./isess show <id-or-prefix> --markdown --tail 20
./isess show <id-or-prefix> --from 10 --to 30 --tools --thinking

# Install the isess Agent Skill (SKILL.md) so coding agents know how to use isess
./isess skill install            # interactive agent picker (or --agent claude,codex,cursor,agy / --all)
./isess skill status
./isess skill uninstall

# Sync with other computers
./isess sync

# Run background auto-indexer + sync daemon (or install macOS launchd / Linux systemd user service)
./isess daemon
./isess service install
```

## Multiple Accounts

To index multiple accounts for an agent (for example, work and personal Claude Code config directories), add `[[index.sources]]` entries in `~/.config/indexed-sessions/config.toml`:

```toml
[[index.sources]]
agent = "claude"
name  = "work"
paths = ["~/.claude"]
sync  = false # optional: index locally, never push to remote sync folder

[[index.sources]]
agent = "claude"
name  = "personal"
paths = ["~/.claude.personal"]

# One account can list multiple paths (e.g. Antigravity IDE + CLI, or Cursor IDE + CLI):
[[index.sources]]
agent = "antigravity"
name  = "work"
paths = ["~/.gemini/antigravity", "~/.gemini/antigravity-cli"]
```

Each entry accepts `paths = [...]` (or single-path shorthand `path = "..."`). When `[[index.sources]]` is present in `config.toml`, **only** the configured sources are indexed, watched by `isess daemon`, shown in `isess status`, and targeted by `isess skill install` (if `[[index.sources]]` is omitted, all 4 default agents are auto-discovered). Filter by account with `--account <name>` in `list`, `search`, and `index`. Run `isess setup` for a guided interactive setup wizard that detects all local agents, or `isess setup --help` (`isess help setup`) for the complete `config.toml` reference and agent setup guide.

## Architecture

- **`sessions/`** — Self-contained, zero-`internal/`-dependency Go library covering discovery and transcript-to-`session.Graph` parsing for Claude Code, Codex, Cursor (IDE `state.vscdb` + Agent CLI JSONL), and Antigravity (`conversation_summaries.db` + `brain/*/logs/transcript.jsonl`). Structured for easy extraction into a shared Go module later.
- **`internal/store/`** — Local pure-Go SQLite (`modernc.org/sqlite`, WAL mode, FTS5 with BM25 ranking) database kept strictly local on each computer (never placed directly inside a cloud-synced folder).
- **`internal/sync/`** — Pluggable `SyncStore` (`List`, `Get`, `Put`, `Delete`) using **immutable per-machine delta segments** (`v1/machines/<machine-id>/deltas/*.jsonl.gz`) and **periodic monthly compaction** (`v1/machines/<machine-id>/compacted/<YYYY-MM>-<hash8>.jsonl.gz`). Starts with an atomic `folder` backend; easily extensible to S3/R2, Git, or HTTP.
- **`internal/daemon/`** — Debounced `fsnotify` watcher + periodic sweep/sync loop + macOS `launchd` / Linux `systemd --user` service installer.
