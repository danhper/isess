# `isess`

[![CI](https://github.com/danhper/isess/actions/workflows/ci.yml/badge.svg)](https://github.com/danhper/isess/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

`isess` collects your coding-agent sessions from all your computers into one archive and lets you (or your agent) search it.

The archive lives in a folder you already sync (Dropbox, iCloud, Syncthing) or an S3 bucket, encrypted if you want. Your old sessions survive even if an agent cleans them up or a laptop dies, and you can search them without the other machines being on.

It works with **Claude Code**, **Codex**, **Cursor** and **Antigravity** (including several accounts per agent), on Linux and macOS.

Your data stays yours: no server, no account, no telemetry. Sessions only go where you point the sync.

<p align="center"><img src="docs/assets/demo.gif" alt="isess list, search and show on sessions from Claude Code, Codex and Antigravity" width="900"></p>

## Faster than grep for agents

In a benchmark, fresh agents answered 99 questions about past sessions (Claude Code, Codex, Cursor, Antigravity), once with `isess` and once by grepping the raw session files. Every answer came from the middle or end of a session.

| | Correct | Tool calls (median) | Time (median) | Time (p90) | Time (max) |
|---|---|---|---|---|---|
| `isess` | 96/99 | 4 | 13s | 20s | 2m44s |
| grep | 99/99 | 8 | 40s | 2m9s | 4m42s |

`isess` was faster on 95 of the 99 questions, and the grep runs took 3.7x as much total time (101 minutes against 27). Grep was more thorough: it answered all 99 fully. On the 3 that `isess` missed, its agent found the right session but returned only one of the two facts (twice), or answered from a related session (once). [How it was run, per-harness results, and its limits](docs/benchmark.md).

## Installation

Prebuilt binaries are available for Linux and macOS (amd64 and arm64). This downloads the latest release, checks it against the published checksums, and installs it to `~/.local/bin`:

```sh
OS=$(uname -s | tr '[:upper:]' '[:lower:]')
ARCH=$(uname -m | sed -e 's/x86_64/amd64/' -e 's/aarch64/arm64/')
TAG=$(curl -fsSL https://api.github.com/repos/danhper/isess/releases/latest | sed -n 's/.*"tag_name": *"\([^"]*\)".*/\1/p')
NAME="isess_${TAG}_${OS}_${ARCH}"
cd "$(mktemp -d)"
curl -fsSLO "https://github.com/danhper/isess/releases/download/${TAG}/${NAME}.tar.gz"
curl -fsSLO "https://github.com/danhper/isess/releases/download/${TAG}/checksums.txt"
grep " ${NAME}.tar.gz\$" checksums.txt | shasum -a 256 -c -
tar -xzf "${NAME}.tar.gz"
mkdir -p ~/.local/bin && install -m 0755 "${NAME}/isess" ~/.local/bin/isess
```

Make sure `~/.local/bin` is on your `PATH`. You can also download a binary from the [releases page](https://github.com/danhper/isess/releases) yourself, or build from source with Go 1.27 or later:

```sh
go install github.com/danhper/isess/cmd/isess@latest
```

Then run the interactive setup. It detects your agents and accounts, asks where to sync (a folder, an `s3://bucket/prefix`, or nowhere) and whether to encrypt, installs the agent skill, runs the first index and sync, and starts the background service (launchd on macOS, a systemd user unit on Linux):

```sh
isess setup
```

To upgrade later, run `isess self-update`. It also refreshes the installed skills and the background service.

### Or let your coding agent set it up

Paste this prompt into Claude Code, Codex, Cursor, or another coding agent. It follows the [agent runbook](docs/agent-setup.md) and asks you before it indexes or syncs anything:

```text
Install and set up isess (https://github.com/danhper/isess) for me by following the agent runbook at https://raw.githubusercontent.com/danhper/isess/main/docs/agent-setup.md. Before enabling sync or running anything that indexes or pushes sessions, ask me which agent accounts to index, whether and where to sync (folder or S3), and whether to encrypt synced data. Finish by verifying the installation with `isess status`.
```

## Quick Start

The examples below assume `isess` is on your `PATH` and `isess setup` has run.

```sh
# Inspect status and detected agent stores
isess status

# Incrementally index local sessions (the background service does this automatically)
isess index

# Full-text search across all machines (or --here for the current git repo)
isess search "sqlite fts5" --agent claude --since 30d
isess search "sync" --here --sort recent
isess search "auth" --session <id-or-prefix>      # list all matching turns in one session
isess search "dropbox wipe" -C 2                  # print 2 messages around each match

# Interactive fuzzy search with fzf
isess search "auth" --fzf | fzf --delimiter='\t' --with-nth=2,3,4,5,6 --preview 'isess show {1}'

# Browse recent sessions (optionally filtered by file or branch) and inspect one
isess list --here --file store.go --branch feat/
isess show <id-or-prefix> --markdown --tail 20
isess show <id-or-prefix> --summary               # first request and final answer only
isess show <id-or-prefix> --from 10 --to 30 --tools --thinking

# Run ad-hoc read-only SQL queries when you need custom joins or aggregations
isess sql --schema
isess sql "SELECT repo_name, COUNT(*) AS sessions FROM sessions GROUP BY repo_name ORDER BY sessions DESC"

# Manage the isess Agent Skill (SKILL.md) separately from setup
isess skill install            # interactive agent picker (or --agent claude,codex,cursor,agy / --all)
isess skill status
isess skill uninstall

# Sync with other computers (optionally with age encryption at rest)
isess encryption init          # generate ~/.config/isess/age.key (or --keychain / --identity-file)
isess encryption migrate       # encrypt existing plaintext synced files in-place
isess sync

# Run background auto-indexer + sync daemon (or install macOS launchd / Linux systemd user service)
isess daemon
isess service install
isess service restart
isess service status

# Self-update binary to the latest release (and refresh installed skills & background service)
isess self-update --check
isess self-update
```

## S3-Compatible Sync

In addition to synced folders (`backend = "folder"`), `isess` supports syncing directly to Amazon S3 or any S3-compatible object storage (**Cloudflare R2**, **MinIO**, **Backblaze B2**, **DigitalOcean Spaces**, **Wasabi**, **Tigris**, **Garage**, **Ceph**, etc.):

```toml
[sync]
backend           = "s3"
compact_threshold = 25

[sync.s3]
bucket   = "my-isess-sessions"
prefix   = "isess"                                     # optional key prefix within the bucket
region   = "auto"                                      # e.g. us-east-1, eu-west-1, auto (R2/Tigris)
endpoint = "https://<account>.r2.cloudflarestorage.com" # omit for AWS S3
# force_path_style = true                              # defaults to true when endpoint is set, false for AWS S3
profile  = "r2"                                        # reads ~/.aws/credentials and ~/.aws/config (including credential_process)
# Or provide credentials directly (or via OS keychain / secret manager):
# access_key_id             = "AKIA..."
# secret_access_key_command = ["security", "find-generic-password", "-a", "isess", "-s", "isess-s3-secret", "-w"]
# secret_access_key         = "..."
```

- **CLI setup**: `isess setup --sync-s3-bucket my-bucket --sync-s3-endpoint https://<account>.r2.cloudflarestorage.com --sync-s3-region auto --sync-s3-profile r2` (add `--yes` for non-interactive use), or enter `s3://my-bucket/isess` at the sync prompt of `isess setup`, which then asks for the endpoint, region, and profile.
- **Credentials for the background service**: the launchd / systemd service doesn't see your shell's environment variables, so keep the keys in a profile (or in `config.toml`) rather than in `AWS_*` / `ISESS_S3_*` variables. A profile named `r2` looks like this (both files mode `0600`):

  ```ini
  # ~/.aws/credentials
  [r2]
  aws_access_key_id     = ...
  aws_secret_access_key = ...

  # ~/.aws/config
  [profile r2]
  region = auto
  ```
- **Self-hosted servers** (MinIO, Garage, Ceph, …): plain `http://` endpoints work, and the region is whatever the server expects (for example `garage` for Garage). Path-style URLs are used by default whenever an endpoint is set.
- **Credentials precedence**: `ISESS_S3_ACCESS_KEY_ID` / `ISESS_S3_SECRET_ACCESS_KEY` (+ optional `ISESS_S3_SESSION_TOKEN`) → `[sync.s3]` `access_key_id` + `secret_access_key` / `secret_access_key_command` → `[sync.s3] profile` (`~/.aws/credentials` & `~/.aws/config`, including `credential_process`, `region`, and `endpoint_url`) → `AWS_ACCESS_KEY_ID` / `AWS_SECRET_ACCESS_KEY` → `AWS_PROFILE` / `[default]` profile. Explicit `isess` config/profile takes precedence over ambient `AWS_*` shell variables so work AWS sessions never interfere with personal sync.
- **Encryption**: `[sync.encryption]` (`age`) works transparently on top of S3 just like folder sync — objects are encrypted client-side before upload (`*.jsonl.gz.age`).

## Sync Encryption (`age`)

Synced session archives (`*.jsonl.gz.age`) can be client-side encrypted at rest using [`age`](https://age-encryption.org/) while keeping the local SQLite + FTS5 DB (`index.db`) unencrypted for fast local search. Both standard `age` keys (X25519 / hybrid) and SSH keys (`ssh-ed25519` / `ssh-rsa`) are supported:

```toml
[sync]
backend     = "folder"
folder_path = "~/Dropbox/isess"

[sync.encryption]
method        = "age"
identity_file = "~/.config/isess/age.key" # mode 0600, kept outside sync folder
# Or load from OS keychain / secret manager (works unattended in launchd/systemd):
# identity_command = ["security", "find-generic-password", "-a", "isess", "-s", "isess-age-key", "-w"]
# identity_command = ["secret-tool", "lookup", "service", "isess-age-key", "account", "isess"]
# Optional explicit multi-recipient list (defaults to the identity's own public key):
# recipients       = ["age1...", "ssh-ed25519 ..."]
# recipients_file  = "~/.config/isess/recipients.txt"
```

- `isess setup --encrypt` (or answering yes in the wizard) generates `~/.config/isess/age.key` and enables encryption; when joining a store that is already encrypted, setup detects it and asks for the existing key (import it first with `isess encryption init --import-stdin`).
- Run `isess encryption init` (or `--keychain` to store in macOS Keychain / Linux Secret Service) to enable encryption, and `isess encryption migrate` to encrypt any existing plaintext `*.jsonl.gz` files across all machines in one step.
- Run `isess encryption status`, `isess encryption pubkey`, `isess encryption export` (helpful when moving a keychain-stored key to another computer, e.g. `isess encryption export | ssh other-mac 'isess encryption init --keychain --import-stdin'`), and `isess encryption reencrypt --old-identity-file <old.key>` for inspection, backup, and key rotation.
- Remote `format.json` records `"encryption": "age"` so unconfigured machines fail closed instead of accidentally pushing plaintext.
- Passphrase-protected SSH keys cannot be decrypted non-interactively by `isess daemon` (`age` cannot decrypt via `ssh-agent`); use a dedicated `age` key file (`0600`) or `identity_command` (OS keychain).

## Multiple Accounts

To index multiple accounts for an agent (for example, work and personal Claude Code config directories), add `[[index.sources]]` entries in `~/.config/isess/config.toml`:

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
# Orca runs each Antigravity session in its own agy-sessions/<hash> root
# (~/.config/orca/agy-sessions or ~/.local/share/orca/agy-sessions on Linux;
# ~/Library/Application Support/orca/agy-sessions on macOS); list the
# agy-sessions directory itself and new sessions are picked up automatically.
```

Each entry lists one or more `paths` for that account. Omit `paths` to use the agent's default location on each machine (`~/.claude`, `~/.codex`, Cursor's and Antigravity's OS-specific stores; `CLAUDE_CONFIG_DIR` and `CODEX_HOME` are ignored so an account always resolves to the same directory), which lets one shared source list (see below) work across Linux and macOS. When `[[index.sources]]` is present in `config.toml`, **only** the configured sources are indexed, watched by `isess daemon`, shown in `isess status`, and targeted by `isess skill install` (if `[[index.sources]]` is omitted, all 4 default agents are auto-discovered). Filter by account with `--account <name>` in `list`, `search`, and `index`. `isess setup` detects every local agent directory (including sibling accounts such as `~/.claude.personal`) and writes these entries for you. See `isess setup --help` (`isess help setup`) for the complete `config.toml` reference and non-interactive flags, or [docs/agent-setup.md](docs/agent-setup.md) for agent-driven setup.

## Skipping Sessions

To leave some sessions out of the index, for example throwaway sessions from scripts that run agents headlessly in temporary directories, list Go regular expressions in `exclude_matching`. A session is skipped when its working directory matches any of them:

```toml
[index]
exclude_matching = ['(^|/)agent-run-']   # any directory in the path starting with "agent-run-"
exclude_paths    = ['/tmp/scratch']      # plain substrings also work
```

Restart the service (`isess service restart`) after changing them. Sessions that were already indexed or synced are kept.

## Sharing Configuration Between Computers

`config.toml` can pull in other config files with a top-level `include`, so settings shared by all your computers can live in your dotfiles (or any synced folder) while each machine keeps its own differences:

```toml
# ~/dotfiles/isess/shared.toml
[index]
exclude_matching = ['(^|/)agent-run-']

# Sources without paths use each machine's default location, so one list
# works on Linux and macOS.
[[index.sources]]
agent = "claude"
name  = "work"

[[index.sources]]
agent = "claude"
name  = "personal"
paths = ["~/.claude.personal"]

[[index.sources]]
agent = "codex"

[sync]
backend     = "folder"
folder_path = "~/Dropbox/isess"

[sync.encryption]
method = "age"
```

```toml
# ~/.config/isess/config.toml
include = ["~/dotfiles/isess/shared.toml"]

machine_id   = "..."
machine_name = "laptop"

[sync.encryption]
identity_file = "~/.config/isess/age.key" # where this machine keeps the key

[index]
max_age_days = 90 # overrides the shared value on this machine only
```

Included files load first, in order, and the including file overrides them. Tables merge key by key; any other value replaces the included one, including arrays such as `exclude_matching` and the whole `[[index.sources]]` list. Paths may use `~` and `$HOME`; relative paths resolve against the including file. Included files can include others. When `isess setup` or `isess encryption` rewrites a config that has `include`, it writes only the values that differ from the included ones, so shared settings stay in the shared file. `isess status` lists the included files.

## Architecture

- **`internal/sessions/`** — Self-contained discovery and direct transcript parsers for Claude Code, Codex (including `.jsonl.zst`), Cursor (IDE `state.vscdb` + Agent CLI JSONL), and Antigravity (`conversation_summaries.db` + `brain/*/.system_generated/logs/transcript_full.jsonl`).
- **`internal/model/`** — Canonical normalized `Session`, `Message`, and `SessionBundle` types, content hashing, workspace/repo inference, and agent slug normalization.
- **`internal/store/`** — Local pure-Go SQLite (`modernc.org/sqlite`, WAL mode, porter-stemmed FTS5 with BM25 ranking) database kept strictly local on each computer (never placed directly inside a cloud-synced folder).
- **`internal/sync/`** — Pluggable `SyncStore` (`List`, `Get`, `Put`, `Delete`) using **immutable per-machine delta segments** (`v1/machines/<machine-id>/deltas/*.jsonl.gz`), **periodic monthly compaction**, atomic `folder` and pure-Go SigV4 `s3` (AWS S3 / R2 / MinIO / B2 / S3-compatible) stores, and optional client-side `age` encryption + OS keychain helpers.
- **`internal/daemon/`** — Debounced file watching with FSEvents on macOS and inotify on Linux, periodic indexing and sync, and service installation for `launchd` and `systemd --user`. If native notifications are unavailable, the watcher polls file metadata.

## Development

Common tasks are defined in the [`justfile`](justfile):

```sh
just check      # go vet, tests, and build
just test-race  # tests with the race detector
just fmt        # gofmt
just run status # run isess from source
```

### Profiling the daemon

Set `ISESS_PPROF` to a listen address to expose Go's `net/http/pprof` endpoints and log the wall time, bytes allocated, and live heap of every index/sync pass. Profiling is off when the variable is unset.

```bash
ISESS_PPROF=127.0.0.1:6061 isess daemon
# or, for the systemd user service:
systemctl --user edit isess   # add: [Service]\nEnvironment=ISESS_PPROF=127.0.0.1:6061
systemctl --user restart isess && journalctl --user -u isess -f | grep 'pass '

go tool pprof -sample_index=alloc_space -top "$(command -v isess)" http://127.0.0.1:6061/debug/pprof/allocs
go tool pprof -top "$(command -v isess)" 'http://127.0.0.1:6061/debug/pprof/profile?seconds=60'
```

## License

[MIT](LICENSE)
