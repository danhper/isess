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

# Sync with other computers (optionally with age encryption at rest)
./isess encryption init          # generate ~/.config/indexed-sessions/age.key (or --keychain / --identity-file)
./isess encryption migrate       # encrypt existing plaintext synced files in-place
./isess sync

# Run background auto-indexer + sync daemon (or install macOS launchd / Linux systemd user service)
./isess daemon
./isess service install
```

## Sync Encryption (`age`)

Synced session archives (`*.jsonl.gz.age`) can be client-side encrypted at rest using [`age`](https://age-encryption.org/) while keeping the local SQLite + FTS5 DB (`index.db`) unencrypted for fast local search. Both standard `age` keys (X25519 / hybrid) and SSH keys (`ssh-ed25519` / `ssh-rsa`) are supported:

```toml
[sync]
backend     = "folder"
folder_path = "~/Dropbox/misc/isess"

[sync.encryption]
method        = "age"
identity_file = "~/.config/indexed-sessions/age.key" # mode 0600, kept outside sync folder
# Or load from OS keychain / secret manager (works unattended in launchd/systemd):
# identity_command = ["security", "find-generic-password", "-a", "isess", "-s", "isess-age-key", "-w"]
# identity_command = ["secret-tool", "lookup", "service", "isess-age-key", "account", "isess"]
# Optional explicit multi-recipient list (defaults to the identity's own public key):
# recipients       = ["age1...", "ssh-ed25519 ..."]
# recipients_file  = "~/.config/indexed-sessions/recipients.txt"
```

- Run `isess encryption init` (or `--keychain` to store in macOS Keychain / Linux Secret Service) to enable encryption, and `isess encryption migrate` to encrypt any existing plaintext `*.jsonl.gz` files across all machines in one step.
- Run `isess encryption status`, `isess encryption pubkey`, `isess encryption export` (helpful when moving a keychain-stored key to another computer, e.g. `isess encryption export | ssh other-mac 'isess encryption init --keychain --import-stdin'`), and `isess encryption reencrypt --old-identity-file <old.key>` for inspection, backup, and key rotation.
- Remote `format.json` records `"encryption": "age"` so unconfigured machines fail closed instead of accidentally pushing plaintext.
- Passphrase-protected SSH keys cannot be decrypted non-interactively by `isess daemon` (`age` cannot decrypt via `ssh-agent`); use a dedicated `age` key file (`0600`) or `identity_command` (OS keychain).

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
# Orca runs each Antigravity session in its own ~/.config/orca/agy-sessions/<hash>
# root; list the agy-sessions directory itself and new sessions are picked up
# automatically.
```

Each entry accepts `paths = [...]` (or single-path shorthand `path = "..."`). When `[[index.sources]]` is present in `config.toml`, **only** the configured sources are indexed, watched by `isess daemon`, shown in `isess status`, and targeted by `isess skill install` (if `[[index.sources]]` is omitted, all 4 default agents are auto-discovered). Filter by account with `--account <name>` in `list`, `search`, and `index`. Run `isess setup` for a guided interactive setup wizard that detects all local agents, or `isess setup --help` (`isess help setup`) for the complete `config.toml` reference and agent setup guide.

## Architecture

- **`sessions/`** — Self-contained, zero-`internal/`-dependency Go library covering discovery and transcript-to-`session.Graph` parsing for Claude Code, Codex, Cursor (IDE `state.vscdb` + Agent CLI JSONL), and Antigravity (`conversation_summaries.db` + `brain/*/logs/transcript.jsonl`). Structured for easy extraction into a shared Go module later.
- **`internal/store/`** — Local pure-Go SQLite (`modernc.org/sqlite`, WAL mode, FTS5 with BM25 ranking) database kept strictly local on each computer (never placed directly inside a cloud-synced folder).
- **`internal/sync/`** — Pluggable `SyncStore` (`List`, `Get`, `Put`, `Delete`) using **immutable per-machine delta segments** (`v1/machines/<machine-id>/deltas/*.jsonl.gz`) and **periodic monthly compaction** (`v1/machines/<machine-id>/compacted/<YYYY-MM>-<hash8>.jsonl.gz`). Starts with an atomic `folder` backend; easily extensible to S3/R2, Git, or HTTP.
- **`internal/daemon/`** — Debounced `fsnotify` watcher + periodic sweep/sync loop + macOS `launchd` / Linux `systemd --user` service installer.
