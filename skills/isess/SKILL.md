---
name: isess
description: >-
  Search, list, and read past coding-agent sessions across Claude Code, Codex, Cursor,
  and Antigravity (including sessions synced from other computers) using the `isess` CLI.
  Use when the user asks what was done previously, what happened in earlier sessions,
  how a problem was solved before, past decisions or context in this or another repo,
  work done on another machine, or explicitly mentions `isess`.
---

# Using `isess` (Indexed Sessions)

`isess` indexes and full-text searches coding-agent sessions from **Claude Code**, **Codex**, **Cursor** (IDE + CLI), and **Antigravity (`agy`)** across all synced machines in a local SQLite + FTS5 database.

## Recommended Workflow

1. **Find candidate sessions first** (never guess session IDs):
   ```sh
   # Recent sessions for the current git repo
   isess list --here -n 20

   # Full-text search in the current repo (omit --here to search all repos)
   isess search "<keywords>" --here -n 15
   ```
   - If the repo was recently renamed or has older sessions under a different folder name, also try `--repo <substr>` or `--workspace <substr>`.
   - Skip the currently running session if it appears at the top of results.

2. **Read transcripts without blowing up output limits**:
   - Check the `MSGS` column from `isess list` (or `message_count` in `--json`) before dumping a session.
   - For short sessions, read directly:
     ```sh
     isess show <id-prefix> --markdown
     ```
   - For long sessions, slice by position, sequence number, or role:
     ```sh
     isess show <id-prefix> --markdown --tail 20
     isess show <id-prefix> --markdown --head 15
     isess show <id-prefix> --markdown --from 40 --to 70
     isess show <id-prefix> --markdown --role user,assistant
     ```
   - `isess search "<query>" --json` returns `match_seq` for each hit so you can jump directly around a match with `--from <seq-5> --to <seq+10>`.

3. **Include extra detail only when needed**:
   - Pass `--tools` to include compact tool-call summaries (off by default).
   - Pass `--thinking` to include model thinking blocks (off by default).
   - Pass `--json` to `list`, `search`, `show`, or `status` for structured output.

## Useful Filters

| Flag | Commands | Purpose |
| --- | --- | --- |
| `--here` | `list`, `search` | Scope to the current working directory's git repository |
| `--repo <substr>` | `list`, `search` | Filter by repository name substring (e.g. `org/repo` or `repo`) |
| `--workspace <substr>` | `list`, `search` | Filter by workspace path substring |
| `--agent <name>` | `list`, `search` | Filter by agent: `claude`, `codex`, `cursor`, `agy` |
| `--account <name>` | `list`, `search` | Filter by named account configured in `[[index.sources]]` (e.g. `work`, `personal`) |
| `--machine <name>` | `list`, `search` | Filter by computer name or machine ID |
| `--since` / `--until` | `list`, `search` | Time window (`24h`, `7d`, `2026-12-01`, or RFC3339) |
| `--role <roles>` | `search`, `show` | Filter by role (`user`, `assistant`, `tool`, `system`) |
| `--include-empty` | `list` | Include 0-message sessions (hidden by default) |
| `--refresh` | `search` | Run a fast incremental local index before searching |

## Troubleshooting Stale Results

- Run `isess status` to check indexed counts by agent/machine, last update time, and whether the background service is running.
- If a very recent local turn is missing, pass `--refresh` to `isess search` or run `isess index`.
- If a session from another computer is missing, run `isess sync --pull-only` (only if the user wants to pull updates).

## Setup & Multi-Account Configuration

- `isess setup` is the single onboarding command (config, agent accounts, sync, `age` encryption, skill, first index, background service). Inspect `isess status --json` and confirm accounts, local-only sources, sync target, and encryption choices with the user before running `isess setup --yes` with flags (e.g. `--sync-folder` or `--sync-s3-bucket`, `--encrypt`, `--source claude/personal=~/.claude.personal`, `--local-source claude/work=~/.claude`).
- Run `isess setup --help` (or `isess help setup`) for every flag, the defaults `--yes` accepts, the full `config.toml` reference (`[[index.sources]]`, `sync = false`, `[sync.s3]`, `[sync.encryption]`), and agent setup notes.
