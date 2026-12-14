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

`isess` was faster on 95 of the 99 questions, and the grep runs took 3.7x as much total time (101 minutes against 27). See [`benchmark.md`](docs/benchmark.md) for more details.

## Installation

### Let your agent install and set it up

Paste this prompt into Claude Code, Codex, Cursor, or another coding agent. It follows the [agent runbook](docs/agent-setup.md) and asks you before it indexes or syncs anything:

```text
Install and set up isess (https://github.com/danhper/isess) for me by following the agent runbook at https://raw.githubusercontent.com/danhper/isess/main/docs/agent-setup.md. Before enabling sync or running anything that indexes or pushes sessions, ask me which agent accounts to index, whether and where to sync (folder or S3), and whether to encrypt synced data. Finish by verifying the installation with `isess status`.
```

### Install manually

Download a binary for Linux or macOS from the [releases page](https://github.com/danhper/isess/releases), or build from source with Go 1.27 or later:

```sh
go install github.com/danhper/isess/cmd/isess@latest
```

Then run `isess setup`. It detects your agents and accounts, asks where to sync (a folder, an `s3://bucket/prefix`, or nowhere) and whether to encrypt, installs the agent skill, and starts the background service (`launchd` on macOS, `systemd` on Linux).

To upgrade later, run `isess self-update`.

## Usage

Once `isess setup` has run, the background service keeps the index and sync up to date (or run `isess index` and `isess sync` manually).

```sh
isess search "sqlite fts5" --agent claude --since 30d
isess search "auth" --here -C 2                  # current git repo, 2 messages of context
isess list --here --branch feat/ --file store.go # recent sessions matching filters
isess show <id-or-prefix>                        # read a session (--summary, --tail 20, --tools)
isess status                                     # index stats, sources, sync and service state
isess sql "SELECT repo_name, COUNT(*) FROM sessions GROUP BY repo_name ORDER BY 2 DESC"
```

Pass `--fzf` to `isess search` for tab-delimited output ready for `fzf`, or run `isess --help` to see all commands.

## Sync, encryption & configuration

- **Sync without corrupting SQLite:** Each computer keeps its own local SQLite + FTS5 index (`~/.local/share/isess/index.db`) and syncs immutable gzipped delta files—never the database itself. Sync to a shared folder or an S3-compatible bucket (AWS S3, Cloudflare R2, MinIO, Backblaze B2, etc.). For S3, store credentials in a `~/.aws/credentials` profile (`--sync-s3-profile`) or `config.toml` rather than shell env vars so the background service can read them.
- **Client-side encryption:** Synced files can be encrypted at rest with [`age`](https://age-encryption.org/) while keeping local search fast. Enable it with `isess setup --encrypt` (file key) or `isess encryption init --keychain` (OS keychain), copy the key to another computer with `isess encryption export | ssh other-host 'isess encryption init --import-stdin'`, or encrypt an existing store with `isess encryption migrate`.
- **Multiple accounts:** `isess setup` detects sibling accounts (such as `~/.claude.personal`) automatically. Manage them under `[[index.sources]]` in `config.toml`, filter with `--account <name>`, and set `sync = false` on any source that should stay local-only.
- **Exclusions & shared config:** Skip throwaway workspaces with `exclude_matching` regexes under `[index]`, and share settings across machines with `include = ["~/dotfiles/isess/shared.toml"]` at the top of `config.toml` (local values override included ones).

Configuration lives at `~/.config/isess/config.toml`—run `isess service restart` after editing it, and `isess setup --help` for the complete `config.toml` reference.

## License

[MIT](LICENSE)
