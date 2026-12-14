# Setting Up `isess` (Agent Runbook)

This guide is for coding agents installing and configuring [`isess`](https://github.com/danhper/isess) on behalf of a user. Follow the steps in order. Do **not** run `isess setup --yes` with sync enabled until you have confirmed account and sync choices with the user—it immediately indexes and pushes sessions to the remote sync store unless `--skip-index` is passed.

---

## 1. Install `isess` in its final `PATH` location

`isess service install` pins the path of the `isess` binary you invoke (`os.Executable()`). Install `isess` to its permanent location on `PATH` **before** running `isess setup` (never run `isess setup` from a temporary or build directory unless you pass `--skip-service`).

First check whether `isess` is already installed:

```sh
command -v isess && isess --version
```

If `isess` is already installed and you just want to upgrade it (along with installed skills and the background service), run:

```sh
isess self-update
```

Otherwise, if not installed (or upgrading from an older version without `self-update`), choose one of the two options below.

### Option A: Prebuilt binary from GitHub Releases (recommended)

Supported platforms: `linux/amd64`, `linux/arm64`, `darwin/amd64`, `darwin/arm64`. Run the block as one command (it's wrapped in a subshell, so its `exit` and `trap` never affect the user's shell):

```sh
(
set -e
OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
ARCH="$(uname -m)"
case "$ARCH" in
  x86_64) ARCH="amd64" ;;
  aarch64|arm64) ARCH="arm64" ;;
  *) echo "Unsupported architecture: $ARCH" >&2; exit 1 ;;
esac

# Resolve latest release tag
TAG="$(curl -fsSL https://api.github.com/repos/danhper/isess/releases/latest \
  | sed -n 's/.*"tag_name": *"\([^"]*\)".*/\1/p' | head -n1)"

ARCHIVE="isess_${TAG}_${OS}_${ARCH}.tar.gz"
BASE_URL="https://github.com/danhper/isess/releases/download/${TAG}"
TMPDIR="$(mktemp -d)"
trap 'rm -rf "$TMPDIR"' EXIT

curl -fsSL "${BASE_URL}/${ARCHIVE}" -o "${TMPDIR}/${ARCHIVE}"
curl -fsSL "${BASE_URL}/checksums.txt" -o "${TMPDIR}/checksums.txt"

# Verify SHA-256
(cd "$TMPDIR" && grep " ${ARCHIVE}\$" checksums.txt | (sha256sum -c - 2>/dev/null || shasum -a 256 -c -))

tar -xzf "${TMPDIR}/${ARCHIVE}" -C "$TMPDIR"
mkdir -p "$HOME/.local/bin"
install -m 0755 "${TMPDIR}/isess_${TAG}_${OS}_${ARCH}/isess" "$HOME/.local/bin/isess"
"$HOME/.local/bin/isess" --version
)
```

If `~/.local/bin` is not yet on `PATH`, add `export PATH="$HOME/.local/bin:$PATH"` to the user's shell profile (or install into `/usr/local/bin/isess` if preferred and writable). Your own shell may be non-interactive and not read that profile: in that case call `~/.local/bin/isess` by its full path, or prefix your commands with `export PATH="$HOME/.local/bin:$PATH";`. The background service records the binary's absolute path, so it does not depend on `PATH`.

### Option B: Install from source (requires Go)

```sh
go install github.com/danhper/isess/cmd/isess@latest
```

Confirm `$(go env GOPATH)/bin` is on `PATH` (or symlink/copy `$(go env GOPATH)/bin/isess` into `~/.local/bin/isess`).

Verify the final binary path before proceeding:

```sh
command -v isess && isess --version
```

---

## 2. Inspect the current machine (read-only)

Run:

```sh
isess status --json
```

Inspect:
- `config_path` and `config_exists` — whether `config.toml` already exists.
- `detected_candidates` — every local agent store `isess` detected on disk, including sibling accounts (`~/.claude.personal`, `~/.codex-work`, etc.), Cursor IDE's `state.vscdb`, Antigravity CLI, and Orca's `agy-sessions` container, along with each candidate's `suggested_name` and `configured` flag. `configured` means the current config already indexes that store. Before any config exists, only the default stores (`~/.claude`, `~/.codex`, …) count as configured, so sibling accounts such as `~/.claude.personal` show `configured: false` even though `isess setup --yes` will add them.
- `sync` and `encryption` — if sync is already configured, also run `isess encryption status`.

---

## 3. Confirm choices with the user

Before writing config or pushing anything to a sync store, confirm anything the user hasn't already specified:

1. **Agent accounts & sources**:
   - Which directories from `detected_candidates` are real accounts (skip backups like `~/.claude.bak`)?
   - What account names (`work`, `personal`, etc.) should be used? *(Use the same names across all of the user's machines so `--account <name>` unifies sessions.)*
   - Should any account stay **local-only** (`sync = false`, indexed locally, never pushed)? *(Setting `sync = false` later does **not** delete sessions that were already pushed.)*
2. **Cross-machine sync**:
   - Local-only (`--no-sync`), shared folder (`--sync-folder`, e.g. iCloud Drive, Dropbox, Syncthing), or S3 / S3-compatible bucket (`--sync-s3-bucket`, e.g. AWS S3, Cloudflare R2, MinIO, Backblaze B2)?
3. **Encryption (`age`)** *(if sync is enabled)*:
   - Encrypt synced archives at rest? *(Recommended.)*
   - Is this a **new** sync store or **joining an existing encrypted store** from another computer?
   - Key storage: file (`~/.config/isess/age.key`, mode `0600` — recommended on headless Linux / SSH) or OS keychain (`--keychain` — macOS Keychain or desktop Linux Secret Service)?
4. **Optional preferences**:
   - Friendly machine name (defaults to hostname).
   - Whether to index full tool inputs/outputs (`index_tool_input` / `index_tool_output` in `config.toml`; off by default because it increases DB size). There is no setup flag for these: if the user wants them, use the two-step approach in section 5 and set them in `config.toml` before the first index.
   - Whether to skip some sessions by working directory, for example throwaway runs from scripts that start agents in temporary directories (`exclude_matching` regular expressions in `config.toml`, also via the two-step approach).

---

## 4. Prepare credentials & encryption keys (when applicable)

Handle any prerequisite below **before** running `isess setup --yes`:

### A. S3 / S3-compatible credentials (daemon-safe)

The installed `launchd` / `systemd` background service does **not** inherit shell environment variables (`ISESS_S3_*`, `AWS_*`). Relying on env vars will make the initial sync succeed during setup and then fail in the background daemon.

Use one of these daemon-safe setups:
- **Preferred (`~/.aws/credentials` + `~/.aws/config` profile):** Configure a named profile (e.g. `r2` or `isess`, supporting static keys or `credential_process`), then pass `--sync-s3-profile <name>` to `isess setup --yes`. Note the different section headers in the two files, and create them with mode `0600`:
  ```ini
  # ~/.aws/credentials
  [isess]
  aws_access_key_id     = <key id>
  aws_secret_access_key = <secret>

  # ~/.aws/config
  [profile isess]
  region = <region>
  ```
  Write the secret without echoing it to the terminal or your output (for example pipe it into `cat > ~/.aws/credentials` from the user's password manager, or have the user paste it into the file).
- **Self-hosted S3 (MinIO, Garage, Ceph, …):** plain `http://` endpoints work, path-style URLs are used automatically when an endpoint is set, and the region is whatever the server expects (`garage` for Garage, usually `us-east-1` for MinIO).
- **Config-based credentials:** Run `isess setup --yes --skip-index --skip-service --sync-s3-bucket ...`, then edit `config.toml` (`0600`) to add `access_key_id` and `secret_access_key_command` (preferred, e.g. OS keychain) or `secret_access_key` under `[sync.s3]`, then run `isess index`, `isess sync`, and `isess service install`.

### B. Joining an already-encrypted sync store (2nd+ machine)

Import the existing `age` key **before** running `isess setup --yes`, otherwise setup cannot decrypt remote objects and refuses to generate a conflicting key:

- **From another machine over SSH:**
  ```sh
  isess encryption export | ssh <new-host> 'isess encryption init --import-stdin'
  # Add --keychain on desktop macOS/Linux if desired (omit on headless Linux or locked macOS keychain over SSH).
  ```
- **Locally on the new machine (no SSH):**
  - Have the user copy their existing `age.key` to `~/.config/isess/age.key` (`chmod 600 ~/.config/isess/age.key`), **or**
  - Pipe the secret key into `isess encryption init --import-stdin` (or `--keychain --import-stdin`).
  - **Never** place the private key inside `sync.folder_path`, and avoid printing/echoing private keys in terminal output.

Then run `isess setup --yes` with the same sync flags—setup detects that the remote store requires `age` encryption and reuses the imported key.

### C. New encrypted store using OS keychain

Do **not** rely on `isess setup --yes --identity-file keychain` alone on a fresh machine: it writes `identity_command` to `config.toml` without generating/storing a key in the keychain, so the initial sync step will fail.

Instead, generate and store the key first:

```sh
isess encryption init --keychain
```

Remind the user to back up the printed secret key in their password manager for other machines, then run `isess setup --yes` with your sync flags (it will preserve the configured keychain `identity_command`).

*(For a file-based key at `~/.config/isess/age.key`, no pre-step is needed—passing `--encrypt` to `isess setup --yes` generates it automatically.)*

---

## 5. Run `isess setup --yes`

Without an interactive TTY, `--yes` is required. Each flag answers the corresponding prompt and `--yes` accepts defaults for everything else.

### Common invocations

```sh
# Local-only (no cross-machine sync)
isess setup --yes --no-sync

# Shared folder sync + age encryption (auto-generates ~/.config/isess/age.key)
isess setup --yes \
  --sync-folder "~/Library/Mobile Documents/com~apple~CloudDocs/isess" \
  --encrypt

# S3 / Cloudflare R2 sync + age encryption (using daemon-safe ~/.aws profile)
isess setup --yes \
  --sync-s3-bucket "my-isess-sessions" \
  --sync-s3-prefix "isess" \
  --sync-s3-endpoint "https://<account>.r2.cloudflarestorage.com" \
  --sync-s3-region "auto" \
  --sync-s3-profile "r2" \
  --encrypt
```

### Multi-account & local-only (`sync = false`) sources

`isess setup --yes` without `--source` adds **every** candidate from `detected_candidates`, sibling accounts included, under its `suggested_name`, and syncs all of them. If that matches what the user approved, you need nothing else. Otherwise there are two ways to configure custom accounts:

1. **Via flags (`--source` / `--local-source`):**
   ```sh
   isess setup --yes \
     --source claude/personal=~/.claude.personal \
     --local-source claude/work=~/.claude \
     --source codex=~/.codex \
     --source "cursor=~/.cursor,<cursor-state.vscdb-path>" \
     --source "antigravity=~/.gemini/antigravity,~/.gemini/antigravity-cli,<orca-agy-sessions-path>" \
     --sync-folder "<path>" --encrypt
   ```
   - Quote each value. `isess` expands `~` itself, so `"claude/personal=~/.claude.personal"` works whatever the shell does.
   - **Important:** Passing `--source` or `--local-source` **replaces all** `[[index.sources]]`. Copy every path you want to keep from `isess status --json` (`detected_candidates`) so you don't drop Cursor IDE's `state.vscdb` or Orca's `agy-sessions` directory.
   - For Orca, always list the `agy-sessions` container itself (`~/Library/Application Support/orca/agy-sessions` on macOS; `~/.config/orca/agy-sessions` or `~/.local/share/orca/agy-sessions` on Linux), **never** its per-session hash subdirectories.

2. **Two-step review-first approach (often safer when tweaking just one account or option):**
   ```sh
   # 1. Auto-detect and write config.toml without indexing, syncing, or starting the service yet:
   isess setup --yes --skip-index --skip-service --sync-folder "<path>" --encrypt
   # 2. Inspect and edit ~/.config/isess/config.toml (e.g. add `sync = false`, rename accounts, or enable `index_tool_input`).
   # 3. Run initial index, sync, and install the background service:
   isess index
   isess sync            # if sync is configured
   isess service install
   ```

> **Note:** Check `isess setup --yes` stdout carefully—migration errors, initial sync errors, and service install warnings are printed without failing the exit code.

---

## 6. Verify the installation

Run these checks and report any errors or warnings to the user:

```sh
isess status
isess service status
isess list -n 5
```

If encryption is enabled, also run:

```sh
isess encryption status
```

Verify:
- `Config:` points to the expected `config.toml` and `Detected local agent sources:` matches what the user approved (with `[local-only]` on any `sync = false` sources).
- `Skills:` shows the `isess` skill installed for the configured agents.
- `Service:` reports running/active.
  - *Headless Linux / container note:* `systemctl --user` requires an active user D-Bus session. A user service also stops when the user's last session ends unless lingering is on: check `loginctl show-user "$USER" -p Linger`, and on a server the user logs out of, suggest `loginctl enable-linger "$USER"` (ask first; it changes a system setting). If service installation failed for that reason, report it to the user and note they can run `isess daemon` under their preferred supervisor.
- When joining an existing store: the setup output's sync line shows `pulled=` greater than 0, and `isess status` lists the other computers under `By machine:`. If it doesn't, run `isess sync` and check its errors.
- If encrypted: `Identity: ... (OK)` and `plaintext=0`. If `plaintext > 0` (e.g. encryption was just enabled on an existing store), run `isess encryption migrate`, re-check `isess encryption status`, and remind the user to run `isess service restart` on their other machines.

---

## 7. Post-setup configuration changes

- For the full `config.toml` reference and every `isess setup` flag, run `isess setup --help`.
- After hand-editing `config.toml`:
  - **Source / sync / daemon changes:** run `isess index` (and `isess sync` if applicable) + `isess service restart`.
  - **Enabling `index_tool_input`, `index_tool_output`, or `index_thinking`:** run `isess index --full` + `isess service restart` (an incremental `isess index` or `isess setup --yes` will not backfill existing sessions).
  - **Sharing settings between computers:** put the shared settings in a separate file (for example one managed by a dotfiles tool) and add `include = ["<path>"]` at the top of each machine's `config.toml`; the local file overrides included values. See the README's "Sharing Configuration Between Computers".
  - **Skipping sessions by workspace:** add Go regular expressions to `exclude_matching` under `[index]` (for example `exclude_matching = ["^/tmp/agent-run-"]` for headless agent runs), then `isess service restart`. Sessions already indexed or synced are kept.
