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
   # Full-text search, with 2 messages of context around each match
   isess search "<keywords>" -C 2 -n 10

   # Scope to the current git repo, or list its recent sessions
   isess search "<keywords>" --here -C 2 -n 10
   isess list --here -n 20
   ```
   - Search with 2-4 distinctive words: a file name, an error string, a command (`"rm -rf"`), a tool, a hostname. Generic words such as `failed`, `fix` or `error` match everything.
   - Every term must appear in the session. Sessions with all terms in one message rank first; hits marked `terms spread across messages` have them in different messages. If nothing has every term, isess says so and falls back to any term, prefix-matched.
   - Use `"quoted phrases"` for exact phrases and `word*` for prefixes (`migrat*` finds migrate, migration, migrated).
   - If the repo was renamed or older sessions live under a different folder, try `--repo <substr>` or `--workspace <substr>` instead of `--here`. Add `--machine`, `--agent` or `--since` when the user mentions them; a computer's hostname (e.g. `yona`) is a `--machine`, not a `--repo`. `--since`/`--until` filter on a session's last update, so widen the window if a dated search comes up empty.
   - Skip the currently running session if it appears in the results.

2. **Read the answer, not the whole transcript**:
   - Each hit shows the matching message number (`#27`). With `-C N` you usually already have the answer; otherwise jump there:
     ```sh
     isess show <id-prefix> --from 24 --to 32      # tool calls included for short ranges
     ```
   - `isess show <id-prefix> --summary` prints only the first request and the agent's final message, which often holds the conclusions, numbers, PR links and commits.
   - To find every matching message inside one session, in order:
     ```sh
     isess search "<query>" --session <id-prefix> --sort seq -C 1
     ```
   - Check the `MSGS` column before dumping a whole session. For long ones, slice: `--tail 20`, `--head 15`, `--from 40 --to 70`, `--role user,assistant`.

3. **Include extra detail only when needed**:
   - Pass `--tools` to include tool-call summaries in wide ranges (narrow `--from/--to` ranges and `search -C` include them already).
   - Pass `--thinking` to include model thinking blocks (off by default).
   - Pass `--json` to `list`, `search`, `show`, or `status` for structured output. `search --json` includes `match_seq`, `match_mode`, and the `context` messages when `-C` is set.

## Useful Filters

| Flag | Commands | Purpose |
| --- | --- | --- |
| `--here` | `list`, `search` | Scope to the current working directory's git repository |
| `--repo <substr>` | `list`, `search` | Filter by repository name substring (e.g. `org/repo` or `repo`) |
| `--workspace <substr>` | `list`, `search` | Filter by workspace path substring |
| `--agent <name>` | `list`, `search` | Filter by agent: `claude`, `codex`, `cursor`, `agy` |
| `--account <name>` | `list`, `search` | Filter by named account configured in `[[index.sources]]` (e.g. `work`, `personal`) |
| `--machine <name>` | `list`, `search` | Filter by computer name or machine ID |
| `--file <substr>` | `list`, `search` | Filter by touched file path substring |
| `--branch <substr>` | `list`, `search` | Filter by git branch substring |
| `--since` / `--until` | `list`, `search` | Time window (`24h`, `7d`, `2026-12-01`, or RFC3339) |
| `--role <roles>` | `search`, `show` | Filter by role(s) (`user`, `assistant`, `tool`, `system`, comma-separated) |
| `--session <id>` | `search` | Search within one session (ID or prefix) and list all matching messages |
| `-C, --context <n>` | `search` | Print N messages before and after each match |
| `--sort <order>` | `search` | Sort results by `relevance` (default, BM25), `recent`, or `seq` (chronological, with `--session`) |
| `--include-empty` | `list` | Include 0-message sessions (hidden by default) |
| `--refresh` | `search`, `sql` | Run a fast incremental local index before querying |

## Read-Only SQL Escape Hatch (`isess sql`)

Use `list`, `search`, and `show` first for normal lookups. When you need a query those commands cannot express — such as cross-turn `AND` within one session, searching raw `tool_input`/`tool_output`/`thinking`, exact `LIKE` substring matching, or aggregations (`DISTINCT repo_name`, token totals, counts by model/branch) — use `isess sql`:

```sh
# Inspect tables, columns, timestamp units, and FTS5 notes on demand
isess sql --schema

# Run a single read-only SQL query (mode=ro + PRAGMA query_only = ON)
isess sql "SELECT repo_name, COUNT(*) AS n FROM sessions GROUP BY repo_name ORDER BY n DESC"
isess sql --json "SELECT id, title FROM sessions WHERE model LIKE '%opus%' ORDER BY updated_at DESC LIMIT 10"
```

- Output is capped by default (`--max-rows 100`, `--max-cell-chars 500`); pass `0` to lift a cap, or `--json` / `--tsv` for machine-readable output.

## Troubleshooting Stale Results

- Run `isess status` to check indexed counts by agent/machine, last update time, and whether the background service is running.
- If a very recent local turn is missing, pass `--refresh` to `isess search` or run `isess index`.
- If a session from another computer is missing, run `isess sync --pull-only` (only if the user wants to pull updates).

## Setup & Multi-Account Configuration

- `isess setup` is the single onboarding command (config, agent accounts, sync, `age` encryption, skill, first index, background service). Inspect `isess status --json` and confirm accounts, local-only sources, sync target, and encryption choices with the user before running `isess setup --yes` with flags (e.g. `--sync-folder` or `--sync-s3-bucket`, `--encrypt`, `--source claude/personal=~/.claude.personal`, `--local-source claude/work=~/.claude`).
- Run `isess setup --help` (or `isess help setup`) for every flag, the defaults `--yes` accepts, the full `config.toml` reference (`[[index.sources]]`, `sync = false`, `[sync.s3]`, `[sync.encryption]`), and agent setup notes.
