package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/danhper/isess/internal/config"
	"github.com/danhper/isess/internal/model"
	"github.com/danhper/isess/internal/skill"
	"github.com/danhper/isess/internal/store"
	"github.com/spf13/cobra"
)

func TestShowFilteringSlicingAndBlankTurnRemoval(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "index.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC).UnixMilli()
	b := &model.SessionBundle{
		Session: &model.Session{
			ID:           "antigravity:sess-abc",
			Agent:        "antigravity",
			NativeID:     "sess-abc",
			MachineID:    "m1",
			MachineName:  "yona",
			Title:        "Test slicing",
			RepoName:     "danhper/isess",
			StartedAt:    now - 10000,
			UpdatedAt:    now,
			MessageCount: 6,
		},
		Messages: []model.Message{
			{Seq: 1, Role: "user", Content: "first user prompt", Timestamp: now - 5000},
			{Seq: 2, Role: "assistant", Content: "", Thinking: "silent thinking before tool call", Timestamp: now - 4000},
			{Seq: 3, Role: "tool", ToolName: "read_file", ToolSummary: "read_file(foo.go) -> ok", Timestamp: now - 3000},
			{Seq: 4, Role: "assistant", Content: "first reply", Timestamp: now - 2000},
			{Seq: 5, Role: "user", Content: "second user prompt", Timestamp: now - 1000},
			{Seq: 6, Role: "assistant", Content: "final reply", Timestamp: now},
		},
	}
	b.Session.ContentHash = model.ComputeHash(b)
	if _, err := st.UpsertSession(ctx, b, true, false); err != nil {
		t.Fatal(err)
	}
	st.Close()

	runCmd := func(args ...string) (string, error) {
		cmd := NewRootCmd()
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		cmd.SetErr(&buf)
		fullArgs := append([]string{"--db", dbPath}, args...)
		cmd.SetArgs(fullArgs)
		err := cmd.Execute()
		return buf.String(), err
	}

	// Default markdown should skip tool (#3) and thinking-only blank assistant (#2).
	out, err := runCmd("show", "sess-abc", "--markdown")
	if err != nil {
		t.Fatalf("show --markdown: %v", err)
	}
	if strings.Contains(out, "### ASSISTANT (#2)") {
		t.Fatalf("expected thinking-only empty assistant turn (#2) to be omitted, got:\n%s", out)
	}
	if strings.Contains(out, "### TOOL (#3)") {
		t.Fatalf("expected tool turn (#3) to be omitted without --tools, got:\n%s", out)
	}
	for _, want := range []string{"### USER (#1)", "### ASSISTANT (#4)", "### USER (#5)", "### ASSISTANT (#6)"} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in output:\n%s", want, out)
		}
	}

	// With --thinking, #2 should appear.
	out, err = runCmd("show", "sess-abc", "--markdown", "--thinking")
	if err != nil {
		t.Fatalf("show --thinking: %v", err)
	}
	if !strings.Contains(out, "### ASSISTANT (#2)") || !strings.Contains(out, "silent thinking before tool call") {
		t.Fatalf("expected #2 thinking block when --thinking set:\n%s", out)
	}

	// --tail 2 should keep only #5 and #6.
	out, err = runCmd("show", "sess-abc", "--markdown", "--tail", "2")
	if err != nil {
		t.Fatalf("show --tail 2: %v", err)
	}
	if strings.Contains(out, "first user prompt") || strings.Contains(out, "first reply") {
		t.Fatalf("unexpected earlier messages in --tail 2:\n%s", out)
	}
	if !strings.Contains(out, "second user prompt") || !strings.Contains(out, "final reply") {
		t.Fatalf("expected last 2 messages in --tail 2:\n%s", out)
	}

	// --role tool should automatically show tools without needing --tools.
	out, err = runCmd("show", "sess-abc", "--role", "tool")
	if err != nil {
		t.Fatalf("show --role tool: %v", err)
	}
	if !strings.Contains(out, "[#3 TOOL") || !strings.Contains(out, "read_file(foo.go)") {
		t.Fatalf("expected tool turn with --role tool:\n%s", out)
	}

	// --from 4 --to 5 --json should slice messages cleanly.
	out, err = runCmd("show", "sess-abc", "--from", "4", "--to", "5", "--json")
	if err != nil {
		t.Fatalf("show --from 4 --to 5 --json: %v", err)
	}
	var gotBundle model.SessionBundle
	if err := json.Unmarshal([]byte(out), &gotBundle); err != nil {
		t.Fatalf("unmarshal json: %v\n%s", err, out)
	}
	if len(gotBundle.Messages) != 2 || gotBundle.Messages[0].Seq != 4 || gotBundle.Messages[1].Seq != 5 {
		t.Fatalf("unexpected sliced json messages: %+v", gotBundle.Messages)
	}

	// Invalid flag combos return errors.
	if _, err := runCmd("show", "sess-abc", "--head", "1", "--tail", "1"); err == nil {
		t.Fatalf("expected error combining --head and --tail")
	}
	if _, err := runCmd("show", "sess-abc", "--from", "5", "--to", "2"); err == nil {
		t.Fatalf("expected error when --from > --to")
	}
}

func TestListSkipsEmptyByDefault(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "index.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().UnixMilli()
	nonEmpty := &model.SessionBundle{
		Session: &model.Session{
			ID:           "codex:non-empty",
			Agent:        "codex",
			NativeID:     "non-empty",
			MachineID:    "m1",
			Title:        "Real session",
			RepoName:     "danhper/isess",
			UpdatedAt:    now - 1000,
			MessageCount: 1,
		},
		Messages: []model.Message{{Seq: 1, Role: "user", Content: "hello"}},
	}
	empty := &model.SessionBundle{
		Session: &model.Session{
			ID:           "cursor:empty-tab",
			Agent:        "cursor",
			NativeID:     "empty-tab",
			MachineID:    "m1",
			Title:        "Empty tab",
			RepoName:     "danhper/isess",
			UpdatedAt:    now,
			MessageCount: 0,
		},
	}
	if _, err := st.UpsertSession(ctx, nonEmpty, true, false); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertSession(ctx, empty, true, false); err != nil {
		t.Fatal(err)
	}
	st.Close()

	runCmd := func(args ...string) (string, error) {
		cmd := NewRootCmd()
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		cmd.SetErr(&buf)
		cmd.SetArgs(append([]string{"--db", dbPath}, args...))
		err := cmd.Execute()
		return buf.String(), err
	}

	out, err := runCmd("list")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if !strings.Contains(out, "Real session") || strings.Contains(out, "Empty tab") {
		t.Fatalf("expected empty session hidden by default:\n%s", out)
	}

	out, err = runCmd("list", "--include-empty")
	if err != nil {
		t.Fatalf("list --include-empty: %v", err)
	}
	if !strings.Contains(out, "Real session") || !strings.Contains(out, "Empty tab") {
		t.Fatalf("expected empty session shown with --include-empty:\n%s", out)
	}
}

func TestSkillInteractivePromptAndCLIHelpers(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".cursor"), 0o755); err != nil {
		t.Fatal(err)
	}
	mgr := &skill.Manager{
		HomeDir: home,
		Getenv:  func(string) string { return "" },
		GOOS:    "linux",
		Content: []byte("# embedded skill\n"),
	}

	// Test interactive selection prompt helper directly with simulated stdin.
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	cmd.SetIn(strings.NewReader("1, cursor\n"))

	targets := mgr.Targets()
	statuses := mgr.Status()
	picked, canceled, err := promptSkillSelection(cmd, mgr, targets, statuses, []int{0, 2}, "Pick:", "detected")
	if err != nil || canceled {
		t.Fatalf("promptSkillSelection: canceled=%v err=%v", canceled, err)
	}
	if len(picked) != 2 || picked[0].ID != "claude" || picked[1].ID != "cursor" {
		t.Fatalf("unexpected picked: %+v", picked)
	}

	// Test non-interactive install + status + uninstall via runSkill* helpers.
	out.Reset()
	if err := runSkillInstall(cmd, mgr, []string{"claude", "agy"}, false, false); err != nil {
		t.Fatalf("runSkillInstall: %v", err)
	}
	if !strings.Contains(out.String(), "installed") || !strings.Contains(out.String(), "antigravity") {
		t.Fatalf("unexpected install output:\n%s", out.String())
	}

	out.Reset()
	if err := runSkillStatus(cmd, mgr, false); err != nil {
		t.Fatalf("runSkillStatus: %v", err)
	}
	if !strings.Contains(out.String(), "claude") || !strings.Contains(out.String(), "installed") {
		t.Fatalf("unexpected status output:\n%s", out.String())
	}

	out.Reset()
	if err := runSkillUninstall(cmd, mgr, []string{"claude"}, false, false); err != nil {
		t.Fatalf("runSkillUninstall: %v", err)
	}
	if !strings.Contains(out.String(), "removed") {
		t.Fatalf("unexpected uninstall output:\n%s", out.String())
	}
}

func TestCLIAccountFiltersAndDisplay(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "index.db")
	cfgPath := filepath.Join(tmp, "config.toml")
	workDir := filepath.Join(tmp, "claude-work")
	personalDir := filepath.Join(tmp, "claude-personal")
	if err := os.MkdirAll(filepath.Join(workDir, "projects"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(personalDir, "projects"), 0o755); err != nil {
		t.Fatal(err)
	}

	cfgTOML := "machine_id = \"m1\"\nmachine_name = \"devbox\"\ndb_path = " + jsonQuote(dbPath) + "\n\n" +
		"[[index.sources]]\nagent = \"claude\"\nname = \"work\"\npaths = [" + jsonQuote(workDir) + "]\nsync = false\n\n" +
		"[[index.sources]]\nagent = \"claude\"\nname = \"personal\"\npaths = [" + jsonQuote(personalDir) + "]\n"
	if err := os.WriteFile(cfgPath, []byte(cfgTOML), 0o600); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC).UnixMilli()
	for _, tc := range []struct {
		id, account, title, content string
		noSync                      bool
	}{
		{"claude_code:w1", "work", "Work auth refactor", "oauth work token", true},
		{"claude_code:p1", "personal", "Personal blog setup", "oauth personal blog", false},
	} {
		b := &model.SessionBundle{
			Session: &model.Session{
				ID:           tc.id,
				Agent:        "claude_code",
				Account:      tc.account,
				NativeID:     strings.TrimPrefix(tc.id, "claude_code:"),
				MachineID:    "m1",
				MachineName:  "devbox",
				Title:        tc.title,
				RepoName:     "org/repo",
				UpdatedAt:    now,
				MessageCount: 1,
				NoSync:       tc.noSync,
			},
			Messages: []model.Message{{Seq: 1, Role: "user", Content: tc.content, Timestamp: now}},
		}
		b.Session.ContentHash = model.ComputeHash(b)
		if _, err := st.UpsertSession(ctx, b, true, false); err != nil {
			t.Fatal(err)
		}
	}
	st.Close()

	runCmd := func(args ...string) (string, error) {
		cmd := NewRootCmd()
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		cmd.SetErr(&buf)
		cmd.SetArgs(append([]string{"--config", cfgPath}, args...))
		err := cmd.Execute()
		return buf.String(), err
	}

	// list --account personal shows claude/personal and hides work.
	out, err := runCmd("list", "--account", "personal")
	if err != nil {
		t.Fatalf("list --account personal: %v", err)
	}
	if !strings.Contains(out, "claude/personal") || !strings.Contains(out, "Personal blog setup") || strings.Contains(out, "Work auth refactor") {
		t.Fatalf("unexpected list --account output:\n%s", out)
	}

	// search --account work finds only the work session.
	out, err = runCmd("search", "oauth", "--account", "work")
	if err != nil {
		t.Fatalf("search --account work: %v", err)
	}
	if !strings.Contains(out, "[claude/work]") || !strings.Contains(out, "Work auth refactor") || strings.Contains(out, "Personal blog setup") {
		t.Fatalf("unexpected search --account output:\n%s", out)
	}

	// show displays the account in markdown and plain output.
	out, err = runCmd("show", "p1", "--markdown")
	if err != nil {
		t.Fatalf("show p1 --markdown: %v", err)
	}
	if !strings.Contains(out, "**Account:** personal") {
		t.Fatalf("expected Account line in show --markdown:\n%s", out)
	}

	// status displays By account and [local-only] tag on work source.
	out, err = runCmd("status")
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	for _, want := range []string{"By account:", "work", "personal", "claude_code (work)", "[local-only]", "claude_code (personal)"} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in status output:\n%s", want, out)
		}
	}
}

func TestSetupAndHelpCommands(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("ISESS_CONFIG", filepath.Join(tmp, "config.toml"))
	t.Setenv("ISESS_DATA_DIR", tmp)

	run := func(args ...string) (string, error) {
		cmd := NewRootCmd()
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		cmd.SetErr(&buf)
		cmd.SetIn(strings.NewReader(""))
		cmd.SetArgs(args)
		err := cmd.Execute()
		return buf.String(), err
	}

	rootHelp, err := run("--help")
	if err != nil {
		t.Fatalf("--help: %v", err)
	}
	if !strings.Contains(rootHelp, "isess setup") || !strings.Contains(rootHelp, "[[index.sources]]") {
		t.Fatalf("expected root --help to point to setup & [[index.sources]]:\n%s", rootHelp)
	}

	// Both `isess setup --help` and `isess help setup` print the complete guide.
	for _, args := range [][]string{{"setup", "--help"}, {"help", "setup"}} {
		out, err := run(args...)
		if err != nil {
			t.Fatalf("args %v failed: %v", args, err)
		}
		for _, want := range []string{
			"~/.config/isess/config.toml",
			"[[index.sources]]",
			"sync  = false",
			"isess setup --yes",
			"--source claude/personal=~/.claude.personal",
			"--local-source",
			"Notes for Coding Agents",
		} {
			if !strings.Contains(out, want) {
				t.Fatalf("expected %q in `isess %s` output:\n%s", want, strings.Join(args, " "), out)
			}
		}
	}

	// Non-interactive `isess setup` without --yes should point to --yes and --help.
	if _, err := run("setup"); err == nil || !strings.Contains(err.Error(), "isess setup --yes") || !strings.Contains(err.Error(), "isess setup --help") {
		t.Fatalf("expected non-interactive error mentioning `isess setup --yes`, got: %v", err)
	}
}

// isolateSetupEnv points HOME and agent env vars at home so `isess setup`
// agent detection and skill installation never touch the real user's dirs.
func isolateSetupEnv(t *testing.T, home string) {
	t.Helper()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
}

func TestSetupInteractiveWizardMultiAccount(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")

	workDir := filepath.Join(home, ".claude")
	personalDir := filepath.Join(home, ".claude.personal")
	backupDir := filepath.Join(home, ".claude.bak")
	codexDir := filepath.Join(home, ".codex")
	agyDir := filepath.Join(home, ".gemini", "antigravity")
	agyCLIDir := filepath.Join(home, ".gemini", "antigravity-cli")
	syncDir := filepath.Join(home, "icloud-sync")
	cfgPath := filepath.Join(home, "config.toml")
	dbPath := filepath.Join(home, "index.db")

	for _, d := range []string{
		filepath.Join(workDir, "projects", "-tmp-work"),
		filepath.Join(personalDir, "projects", "-tmp-personal"),
		backupDir,
		codexDir,
		agyDir,
		agyCLIDir,
		syncDir,
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Drop one minimal Claude transcript in each active account.
	writeTx := func(root, sid, prompt string) {
		p := filepath.Join(root, "projects", "-tmp-work", sid+".jsonl")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		data := `{"type":"user","uuid":"u1","sessionId":"` + sid + `","cwd":"/tmp/repo","timestamp":"2026-12-08T10:00:00Z","message":{"role":"user","content":"` + prompt + `"}}` + "\n" +
			`{"type":"assistant","uuid":"a1","parentUuid":"u1","sessionId":"` + sid + `","cwd":"/tmp/repo","timestamp":"2026-12-08T10:00:05Z","message":{"id":"m1","role":"assistant","model":"claude-sonnet","content":[{"type":"text","text":"done"}]}}` + "\n"
		if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeTx(workDir, "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", "work task")
	writeTx(personalDir, "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb", "personal task")

	// Detected candidates in order:
	//   1. claude (~/.claude)
	//   2. claude (~/.claude.personal)
	//   3. codex (~/.codex)
	//   4. antigravity (~/.gemini/antigravity, ~/.gemini/antigravity-cli)
	// Simulated interactive answers (Enter accepts [Y/n] defaults!):
	answers := strings.Join([]string{
		"my-mac",            // 1. Machine name
		syncDir,             // 2. Sync folder
		"",                  // 2b. Encrypt synced sessions with age? [y/N] -> N
		"",                  // 3. Include claude (~/.claude)? [Y/n] -> Y
		"",                  //    Account name [work] -> work
		"n",                 //    Sync "claude/work"? -> n (local-only)
		"",                  // 4. Include claude (~/.claude.personal)? [Y/n] -> Y
		"",                  //    Account name [personal] -> personal
		"",                  //    Sync "claude/personal"? [Y/n] -> Y
		"",                  // 5. Include codex (~/.codex)? [Y/n] -> Y
		"work",              //    Account name [] -> work
		"",                  //    Sync "codex/work"? [Y/n] -> Y
		"",                  // 6. Include antigravity (~/.gemini/antigravity, ~/.gemini/antigravity-cli)? [Y/n] -> Y
		"work",              //    Account name [] -> work
		"",                  //    Sync "antigravity/work"? [Y/n] -> Y
		"y",                 // 7. Add another agent source? -> y
		"codex",             //    Agent -> codex
		"~/.codex.personal", //    Path (default blank since ~/.codex already added)
		"",                  //    Account name [personal] -> personal
		"",                  //    Sync? [Y/n] -> Y
		"n",                 // 8. Add another agent source? -> n
		"",                  // 9. Install agent skill? [Y/n] -> Y
		"",                  //    Skill selection [detected] -> Enter
		"",                  // 10. Index now? [Y/n] -> Y
		"",                  // 11. Sync now? [Y/n] -> Y
		"",                  // 12. Install background service? [Y/n] -> Y
	}, "\n") + "\n"

	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	cmd.SetIn(strings.NewReader(answers))

	serviceInstalled := false
	deps := setupDeps{
		homeDir: home,
		getenv:  func(string) string { return "" },
		goos:    "linux",
		installService: func(binPath, cfgP, logDir string) (string, error) {
			serviceInstalled = true
			return "/tmp/fake-isess.service", nil
		},
		serviceStatus: func() (string, error) { return "not installed", nil },
		skipTTYCheck:  true,
	}

	flags := &appFlags{configPath: cfgPath, dbPath: dbPath}
	if err := runSetup(context.Background(), cmd, flags, &setupOptions{}, deps); err != nil {
		t.Fatalf("runSetupWizard: %v\nOutput:\n%s", err, out.String())
	}

	// Verify saved config.toml.
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("Load saved config: %v", err)
	}
	if cfg.MachineName != "my-mac" || cfg.Sync.Backend != "folder" || cfg.Sync.FolderPath != syncDir {
		t.Fatalf("unexpected saved config: %+v", cfg)
	}
	if len(cfg.Index.Sources) != 5 {
		t.Fatalf("expected 5 configured sources (2 claude + 1 detected codex + 1 antigravity + 1 added codex), got %+v", cfg.Index.Sources)
	}
	if cfg.Index.Sources[0].Name != "work" || cfg.Index.Sources[0].SyncEnabled() {
		t.Fatalf("expected claude work source with sync=false, got %+v", cfg.Index.Sources[0])
	}
	if cfg.Index.Sources[1].Name != "personal" || !cfg.Index.Sources[1].SyncEnabled() {
		t.Fatalf("expected claude personal source with sync=true, got %+v", cfg.Index.Sources[1])
	}
	if cfg.Index.Sources[2].Agent != "codex" || len(cfg.Index.Sources[2].Paths) != 1 || cfg.Index.Sources[2].Paths[0] != codexDir || cfg.Index.Sources[2].Name != "work" {
		t.Fatalf("expected detected codex source, got %+v", cfg.Index.Sources[2])
	}
	if cfg.Index.Sources[3].Agent != "antigravity" || cfg.Index.Sources[3].Name != "work" || len(cfg.Index.Sources[3].Paths) != 2 ||
		cfg.Index.Sources[3].Paths[0] != agyDir || cfg.Index.Sources[3].Paths[1] != agyCLIDir {
		t.Fatalf("expected detected antigravity source with both IDE and CLI paths, got %+v", cfg.Index.Sources[3])
	}
	if cfg.Index.Sources[4].Agent != "codex" || len(cfg.Index.Sources[4].Paths) != 1 || cfg.Index.Sources[4].Paths[0] != filepath.Join(home, ".codex.personal") || cfg.Index.Sources[4].Name != "personal" {
		t.Fatalf("expected manually added second codex source, got %+v", cfg.Index.Sources[4])
	}
	if !strings.Contains(out.String(), "Include codex (~/.codex)? [Y/n]:") {
		t.Fatalf("expected detected codex prompt with [Y/n] default:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "Include antigravity (~/.gemini/antigravity, ~/.gemini/antigravity-cli)? [Y/n]:") {
		t.Fatalf("expected detected antigravity prompt with [Y/n] default:\n%s", out.String())
	}

	// Verify SKILL.md installed into both accounts.
	for _, skillPath := range []string{
		filepath.Join(workDir, "skills", "isess", "SKILL.md"),
		filepath.Join(personalDir, "skills", "isess", "SKILL.md"),
	} {
		if _, err := os.Stat(skillPath); err != nil {
			t.Fatalf("expected skill installed at %s: %v", skillPath, err)
		}
	}

	// Verify both sessions indexed and only personal synced.
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	stats, err := st.Stats(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if stats.ByAccount["work"] != 1 || stats.ByAccount["personal"] != 1 {
		t.Fatalf("expected 1 work and 1 personal session indexed, got %+v", stats.ByAccount)
	}
	if !serviceInstalled {
		t.Fatalf("expected background service installer hook to be invoked")
	}
}

func TestServiceRestartCLI(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	run := func(args ...string) (string, error) {
		cmd := NewRootCmd()
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		cmd.SetErr(&buf)
		cmd.SetArgs(args)
		err := cmd.Execute()
		return buf.String(), err
	}

	helpOut, err := run("service", "--help")
	if err != nil {
		t.Fatalf("service --help: %v", err)
	}
	for _, sub := range []string{"install", "uninstall", "restart", "status"} {
		if !strings.Contains(helpOut, sub) {
			t.Fatalf("expected %q in service --help output:\n%s", sub, helpOut)
		}
	}

	if _, err := run("service", "restart"); err == nil || !strings.Contains(err.Error(), "not installed") || !strings.Contains(err.Error(), "isess service install") {
		t.Fatalf("expected not-installed error from service restart, got: %v", err)
	}
}

func jsonQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestSetupYesAcceptsDetectedDefaults(t *testing.T) {
	home := t.TempDir()
	isolateSetupEnv(t, home)

	workDir := filepath.Join(home, ".claude")
	personalDir := filepath.Join(home, ".claude.personal")
	for _, d := range []string{
		filepath.Join(workDir, "projects"),
		filepath.Join(personalDir, "projects"),
		filepath.Join(home, ".claude.bak"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cfgPath := filepath.Join(home, "config.toml")
	dbPath := filepath.Join(home, "index.db")
	syncDir := filepath.Join(home, "sync")

	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	cmd.SetIn(strings.NewReader("")) // never read in --yes mode

	serviceInstalled := false
	deps := setupDeps{
		homeDir: home,
		getenv:  func(string) string { return "" },
		goos:    "linux",
		installService: func(binPath, cfgP, logDir string) (string, error) {
			serviceInstalled = true
			return "/tmp/fake-isess.service", nil
		},
		serviceStatus: func() (string, error) { return "not installed", nil },
	}
	opts := &setupOptions{yes: true, machineName: "agent-box", syncFolder: syncDir, encrypt: true}
	if err := runSetup(context.Background(), cmd, &appFlags{configPath: cfgPath, dbPath: dbPath}, opts, deps); err != nil {
		t.Fatalf("runSetup --yes: %v\n%s", err, out.String())
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MachineName != "agent-box" || cfg.Sync.Backend != "folder" || cfg.Sync.FolderPath != syncDir {
		t.Fatalf("unexpected config: %+v", cfg)
	}
	if !cfg.Sync.Encryption.Enabled() {
		t.Fatalf("expected --encrypt to enable age encryption, got %+v", cfg.Sync.Encryption)
	}
	if _, err := os.Stat(cfg.Sync.Encryption.IdentityFile); err != nil {
		t.Fatalf("expected generated age key: %v", err)
	}
	if len(cfg.Index.Sources) != 2 ||
		cfg.Index.Sources[0].Paths[0] != workDir || cfg.Index.Sources[0].Name != "work" ||
		cfg.Index.Sources[1].Paths[0] != personalDir || cfg.Index.Sources[1].Name != "personal" {
		t.Fatalf("expected both detected claude accounts (no backup) with suggested names, got %+v", cfg.Index.Sources)
	}
	for _, dir := range []string{workDir, personalDir} {
		if _, err := os.Stat(filepath.Join(dir, "skills", "isess", "SKILL.md")); err != nil {
			t.Fatalf("expected skill installed in %s: %v", dir, err)
		}
	}
	if !serviceInstalled {
		t.Fatalf("expected service install with --yes")
	}

	// Re-running with --source replaces the sources and keeps everything else.
	out.Reset()
	opts = &setupOptions{
		yes:          true,
		sources:      []string{"claude/personal=~/.claude.personal"},
		localSources: []string{"claude/work=~/.claude"},
		skipSkill:    true,
		skipIndex:    true,
		skipService:  true,
	}
	if err := runSetup(context.Background(), cmd, &appFlags{configPath: cfgPath, dbPath: dbPath}, opts, deps); err != nil {
		t.Fatalf("runSetup --source: %v\n%s", err, out.String())
	}
	cfg, err = config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MachineName != "agent-box" || cfg.Sync.FolderPath != syncDir || !cfg.Sync.Encryption.Enabled() {
		t.Fatalf("expected re-run to keep existing settings, got %+v", cfg)
	}
	if len(cfg.Index.Sources) != 2 ||
		cfg.Index.Sources[0].Name != "personal" || !cfg.Index.Sources[0].SyncEnabled() ||
		cfg.Index.Sources[1].Name != "work" || cfg.Index.Sources[1].SyncEnabled() {
		t.Fatalf("expected sources from flags (work local-only), got %+v", cfg.Index.Sources)
	}
}

func TestSetupFlagValidation(t *testing.T) {
	home := t.TempDir()
	isolateSetupEnv(t, home)
	deps := setupDeps{homeDir: home, getenv: func(string) string { return "" }, goos: "linux"}
	flags := &appFlags{configPath: filepath.Join(home, "config.toml"), dbPath: filepath.Join(home, "index.db")}

	for name, tc := range map[string]struct {
		opts setupOptions
		want string
	}{
		"folder+s3":          {setupOptions{yes: true, syncFolder: home, s3Bucket: "b"}, "mutually exclusive"},
		"no-sync+encrypt":    {setupOptions{yes: true, noSync: true, encrypt: true}, "require a sync destination"},
		"encrypt w/o sync":   {setupOptions{yes: true, encrypt: true}, "require a sync destination"},
		"bad source":         {setupOptions{yes: true, sources: []string{"claude"}}, "expected agent[/name]=path"},
		"unknown agent":      {setupOptions{yes: true, sources: []string{"vim=~/.vim"}}, "unknown agent"},
		"s3 without bucket":  {setupOptions{yes: true, s3RegionSet: true, s3Region: "auto"}, "--sync-s3-bucket is required"},
		"no tty without yes": {setupOptions{}, "isess setup --yes"},
	} {
		t.Run(name, func(t *testing.T) {
			cmd := &cobra.Command{}
			cmd.SetOut(io.Discard)
			cmd.SetIn(strings.NewReader(""))
			opts := tc.opts
			err := runSetup(context.Background(), cmd, flags, &opts, deps)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestStatusShowsConfigPathAndUnconfiguredCandidates(t *testing.T) {
	home := t.TempDir()
	isolateSetupEnv(t, home)

	workDir := filepath.Join(home, ".claude")
	personalDir := filepath.Join(home, ".claude.personal")
	for _, d := range []string{
		filepath.Join(workDir, "projects"),
		filepath.Join(personalDir, "projects"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	cfgPath := filepath.Join(home, ".config", "isess", "config.toml")
	dbPath := filepath.Join(home, "index.db")

	runStatus := func(extraArgs ...string) (string, error) {
		cmd := NewRootCmd()
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		cmd.SetErr(&buf)
		args := append([]string{"--config", cfgPath, "--db", dbPath, "status"}, extraArgs...)
		cmd.SetArgs(args)
		err := cmd.Execute()
		return buf.String(), err
	}

	// Before config exists: reports config path as not created and surfaces ~/.claude.personal.
	out, err := runStatus()
	if err != nil {
		t.Fatalf("status before config: %v", err)
	}
	for _, want := range []string{
		"Config:    " + cfgPath + " (not created yet)",
		"Additional detected agent directories (not configured):",
		personalDir,
		"(suggested name: personal)",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in status output:\n%s", want, out)
		}
	}

	// JSON output exposes config_path, config_exists=false, and detected_candidates.
	jsonOut, err := runStatus("--json")
	if err != nil {
		t.Fatalf("status --json: %v", err)
	}
	var payload struct {
		ConfigPath         string            `json:"config_path"`
		ConfigExists       bool              `json:"config_exists"`
		DetectedCandidates []statusCandidate `json:"detected_candidates"`
	}
	if err := json.Unmarshal([]byte(jsonOut), &payload); err != nil {
		t.Fatalf("unmarshal status --json: %v\n%s", err, jsonOut)
	}
	if payload.ConfigPath != cfgPath || payload.ConfigExists {
		t.Fatalf("unexpected config fields: path=%q exists=%v", payload.ConfigPath, payload.ConfigExists)
	}
	if len(payload.DetectedCandidates) != 2 {
		t.Fatalf("expected 2 detected candidates, got %+v", payload.DetectedCandidates)
	}
	var sawWork, sawPersonal bool
	for _, c := range payload.DetectedCandidates {
		if len(c.Paths) == 1 && c.Paths[0] == workDir && c.Configured && c.SuggestedName == "work" {
			sawWork = true
		}
		if len(c.Paths) == 1 && c.Paths[0] == personalDir && !c.Configured && c.SuggestedName == "personal" {
			sawPersonal = true
		}
	}
	if !sawWork || !sawPersonal {
		t.Fatalf("unexpected detected_candidates: %+v", payload.DetectedCandidates)
	}

	// Once both accounts are configured, config exists and no unconfigured candidates remain.
	cfg := config.Default()
	cfg.Index.Sources = []config.SourceConfig{
		{Agent: "claude", Name: "work", Paths: []string{workDir}},
		{Agent: "claude", Name: "personal", Paths: []string{personalDir}},
	}
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}
	out, err = runStatus()
	if err != nil {
		t.Fatalf("status after config: %v", err)
	}
	if !strings.Contains(out, "Config:    "+cfgPath+"\n") {
		t.Fatalf("expected existing config path in status output:\n%s", out)
	}
	if strings.Contains(out, "Additional detected agent directories") {
		t.Fatalf("did not expect unconfigured candidates once all are configured:\n%s", out)
	}
}

func TestSearchSessionSortFileBranchAndSQLCLI(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "index.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 10, 15, 0, 0, 0, time.UTC).UnixMilli()
	s1 := &model.SessionBundle{
		Session: &model.Session{
			ID:           "claude_code:alpha-111",
			Agent:        "claude_code",
			NativeID:     "alpha-111",
			MachineID:    "m1",
			MachineName:  "devbox",
			Title:        "Caching caching caching",
			RepoName:     "danhper/isess",
			GitBranch:    "feat/cache",
			StartedAt:    now - 50000,
			UpdatedAt:    now - 40000,
			MessageCount: 3,
			FilesTouched: []string{"internal/store/store.go"},
		},
		Messages: []model.Message{
			{Seq: 1, Role: "user", Content: "Implement caching for queries", Timestamp: now - 50000},
			{Seq: 2, Role: "tool", ToolName: "Bash", ToolSummary: "go test caching", Timestamp: now - 45000},
			{Seq: 3, Role: "assistant", Content: "Added caching layer with tests", Timestamp: now - 40000},
		},
	}
	s1.Session.ContentHash = model.ComputeHash(s1)

	s2 := &model.SessionBundle{
		Session: &model.Session{
			ID:           "codex:beta-222",
			Agent:        "codex",
			NativeID:     "beta-222",
			MachineID:    "m1",
			MachineName:  "devbox",
			Title:        "Docs update",
			RepoName:     "danhper/isess",
			GitBranch:    "docs/readme",
			StartedAt:    now - 1000,
			UpdatedAt:    now,
			MessageCount: 1,
			FilesTouched: []string{"README.md"},
		},
		Messages: []model.Message{
			{Seq: 1, Role: "user", Content: "Mention caching briefly in docs", Timestamp: now},
		},
	}
	s2.Session.ContentHash = model.ComputeHash(s2)

	for _, b := range []*model.SessionBundle{s1, s2} {
		if _, err := st.UpsertSession(ctx, b, true, false); err != nil {
			t.Fatal(err)
		}
	}
	st.Close()

	runCmd := func(stdin string, args ...string) (string, error) {
		cmd := NewRootCmd()
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		cmd.SetErr(&buf)
		cmd.SetIn(strings.NewReader(stdin))
		cmd.SetArgs(append([]string{"--db", dbPath}, args...))
		err := cmd.Execute()
		return buf.String(), err
	}

	// list --file and --branch
	out, err := runCmd("", "list", "--file", "store.go")
	if err != nil || !strings.Contains(out, "Caching caching caching") || strings.Contains(out, "Docs update") {
		t.Fatalf("list --file: out=%q err=%v", out, err)
	}
	out, err = runCmd("", "list", "--branch", "docs/readme")
	if err != nil || !strings.Contains(out, "Docs update") || strings.Contains(out, "Caching caching caching") {
		t.Fatalf("list --branch: out=%q err=%v", out, err)
	}

	// search --sort recent puts beta-222 before alpha-111
	out, err = runCmd("", "search", "caching", "--sort", "recent", "--json")
	if err != nil {
		t.Fatalf("search --sort recent: %v", err)
	}
	var hits []store.SearchHit
	if err := json.Unmarshal([]byte(out), &hits); err != nil {
		t.Fatalf("unmarshal search json: %v\n%s", err, out)
	}
	if len(hits) != 2 || hits[0].Session.ID != "codex:beta-222" {
		t.Fatalf("expected beta-222 first under --sort recent, got %+v", hits)
	}

	// search --session lists all matching messages in one session
	out, err = runCmd("", "search", "caching", "--session", "alpha-111", "--role", "user,assistant")
	if err != nil {
		t.Fatalf("search --session: %v", err)
	}
	if !strings.Contains(out, "#1 user:") || !strings.Contains(out, "#3 assistant:") || strings.Contains(out, "#2 tool:") {
		t.Fatalf("unexpected search --session output:\n%s", out)
	}

	// sql --schema works even if DB doesn't exist
	missingCmd := NewRootCmd()
	var schemaBuf bytes.Buffer
	missingCmd.SetOut(&schemaBuf)
	missingCmd.SetErr(&schemaBuf)
	missingCmd.SetArgs([]string{"--db", filepath.Join(t.TempDir(), "nonexistent.db"), "sql", "--schema"})
	if err := missingCmd.Execute(); err != nil {
		t.Fatalf("sql --schema: %v", err)
	}
	if !strings.Contains(schemaBuf.String(), "CREATE TABLE sessions") || !strings.Contains(schemaBuf.String(), "messages_fts") {
		t.Fatalf("unexpected schema output:\n%s", schemaBuf.String())
	}

	// sql table output + truncation notices
	out, err = runCmd("", "sql", "--max-rows", "1", "--max-cell-chars", "5", "SELECT id, title FROM sessions ORDER BY id")
	if err != nil {
		t.Fatalf("sql table: %v", err)
	}
	if !strings.Contains(out, "showing first 1 rows") || !strings.Contains(out, "cells truncated at 5 chars") {
		t.Fatalf("expected truncation footers in sql table output:\n%s", out)
	}

	// sql --json
	out, err = runCmd("", "sql", "--json", "SELECT id, git_branch FROM sessions ORDER BY updated_at DESC")
	if err != nil {
		t.Fatalf("sql --json: %v", err)
	}
	var sqlRes store.SQLResult
	if err := json.Unmarshal([]byte(out), &sqlRes); err != nil {
		t.Fatalf("unmarshal sql json: %v\n%s", err, out)
	}
	if sqlRes.RowCount != 2 || sqlRes.Rows[0][0] != "codex:beta-222" || sqlRes.Rows[0][1] != "docs/readme" {
		t.Fatalf("unexpected sql --json result: %+v", sqlRes)
	}

	// sql --tsv via piped stdin
	out, err = runCmd("SELECT id, git_branch FROM sessions WHERE git_branch = 'feat/cache'\n", "sql", "--tsv")
	if err != nil {
		t.Fatalf("sql --tsv stdin: %v", err)
	}
	if !strings.Contains(out, "id\tgit_branch\nclaude_code:alpha-111\tfeat/cache\n") {
		t.Fatalf("unexpected sql --tsv output:\n%s", out)
	}

	// sql rejects writes and invalid flag combos
	if _, err := runCmd("", "sql", "DELETE FROM sessions"); err == nil {
		t.Fatalf("expected sql write query to fail")
	}
	if _, err := runCmd("", "sql", "--json", "--tsv", "SELECT 1"); err == nil {
		t.Fatalf("expected --json --tsv to fail")
	}
	if _, err := runCmd("", "sql", "--max-rows", "-1", "SELECT 1"); err == nil {
		t.Fatalf("expected negative --max-rows to fail")
	}
}

func TestIndexCommandMaxAgeDaysAndSinceOverride(t *testing.T) {
	tmp := t.TempDir()
	claudeRoot := filepath.Join(tmp, "claude")
	projDir := filepath.Join(claudeRoot, "projects", "-tmp-repo")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}

	writeSession := func(id, prompt string, ageDays int) {
		t.Helper()
		p := filepath.Join(projDir, id+".jsonl")
		content := `{"type":"user","uuid":"u1","sessionId":"` + id + `","cwd":"/tmp/repo","timestamp":"2026-12-08T10:00:00Z","message":{"role":"user","content":"` + prompt + `"}}` + "\n"
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		mod := time.Now().UTC().AddDate(0, 0, -ageDays)
		if err := os.Chtimes(p, mod, mod); err != nil {
			t.Fatal(err)
		}
	}
	writeSession("sess-new", "fresh session", 2)
	writeSession("sess-old", "older session", 60)

	cfgPath := filepath.Join(tmp, "config.toml")
	dbPath := filepath.Join(tmp, "index.db")
	cfg := config.Default()
	cfg.DBPath = dbPath
	cfg.Index.MaxAgeDays = 30
	cfg.Index.Sources = []config.SourceConfig{
		{Agent: "claude", Paths: []string{claudeRoot}},
	}
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}

	runIndex := func(extra ...string) (string, error) {
		cmd := NewRootCmd()
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		cmd.SetErr(&buf)
		cmd.SetArgs(append([]string{"--config", cfgPath, "index"}, extra...))
		err := cmd.Execute()
		return buf.String(), err
	}

	// Respects max_age_days = 30 from config.toml.
	out, err := runIndex()
	if err != nil {
		t.Fatalf("index: %v\n%s", err, out)
	}
	if !strings.Contains(out, "Indexed 1 sessions (discovered=1") {
		t.Fatalf("expected 1 session indexed under max_age_days=30, got:\n%s", out)
	}

	// Explicit --since 90d overrides max_age_days = 30 and picks up sess-old.
	out, err = runIndex("--since", "90d")
	if err != nil {
		t.Fatalf("index --since 90d: %v\n%s", err, out)
	}
	if !strings.Contains(out, "Indexed 1 sessions (discovered=2") {
		t.Fatalf("expected 1 additional session indexed with --since 90d, got:\n%s", out)
	}
}

func TestSearchContextAndShowSummaryForAgents(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "index.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	b := &model.SessionBundle{
		Session: &model.Session{
			ID: "claude_code:ctx-1", Agent: "claude_code", NativeID: "ctx-1", MachineID: "m1",
			Title: "Reinstall", UpdatedAt: 1000, MessageCount: 6,
		},
		Messages: []model.Message{
			{Seq: 1, Role: "user", Content: "reinstall everything and empty the sync folder"},
			{Seq: 2, Role: "assistant", Content: "Emptying the dropbox folder now."},
			{Seq: 3, Role: "tool", ToolName: "Bash", ToolSummary: "Bash(rm -rf ~/Dropbox/x/*) -> zsh: no matches found"},
			{Seq: 4, Role: "assistant", Content: "The glob failed, so I wiped it with find instead."},
			{Seq: 5, Role: "user", Content: "thanks"},
			{Seq: 6, Role: "assistant", Content: "All done: both machines reinstalled."},
		},
	}
	b.Session.ContentHash = model.ComputeHash(b)
	if _, err := st.UpsertSession(ctx, b, true, false); err != nil {
		t.Fatal(err)
	}
	st.Close()

	runCmd := func(args ...string) (string, error) {
		cmd := NewRootCmd()
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		cmd.SetErr(&buf)
		cmd.SetArgs(append([]string{"--db", dbPath}, args...))
		err := cmd.Execute()
		return buf.String(), err
	}

	// -C prints neighbours, tool calls included, marks the match, and shows
	// the match's seq on the hit line.
	out, err := runCmd("search", "glob", "-C", "1")
	if err != nil {
		t.Fatalf("search -C: %v", err)
	}
	for _, want := range []string{"#4 assistant:", "  #3 TOOL: Bash(rm -rf", "> #4 ASSISTANT: The glob failed", "  #5 USER: thanks"} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in search -C output:\n%s", want, out)
		}
	}
	if strings.Contains(out, "#2 ASSISTANT") {
		t.Fatalf("context should stop at 1 message before the match:\n%s", out)
	}

	// Terms in different messages still find the session, labelled as such.
	out, err = runCmd("search", "dropbox glob")
	if err != nil {
		t.Fatalf("search spread: %v", err)
	}
	if !strings.Contains(out, "terms spread across messages") {
		t.Fatalf("expected spread label:\n%s", out)
	}

	// No session has every term: say so, then show any-term matches.
	out, err = runCmd("search", "glob nonexistentterm")
	if err != nil {
		t.Fatalf("search fallback: %v", err)
	}
	if !strings.Contains(out, "nothing contains every term") || !strings.Contains(out, "Reinstall") {
		t.Fatalf("expected any-term fallback:\n%s", out)
	}

	// JSON carries the mode and the context messages.
	out, err = runCmd("search", "glob", "-C", "1", "--json")
	if err != nil {
		t.Fatalf("search --json: %v", err)
	}
	var hits []store.SearchHit
	if err := json.Unmarshal([]byte(out), &hits); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, out)
	}
	if len(hits) != 1 || hits[0].MatchMode != store.MatchMessage || len(hits[0].Context) != 3 {
		t.Fatalf("unexpected JSON hits: %+v", hits)
	}

	// --sort seq lists a session's matches in order.
	out, err = runCmd("search", "dropbox OR glob OR wiped", "--session", "ctx-1", "--sort", "seq")
	if err != nil {
		t.Fatalf("search --sort seq: %v", err)
	}
	if i2, i4 := strings.Index(out, "#2 "), strings.Index(out, "#4 "); i2 < 0 || i4 < 0 || i2 > i4 {
		t.Fatalf("expected #2 before #4:\n%s", out)
	}

	// --summary shows the first request and the final message only.
	out, err = runCmd("show", "ctx-1", "--summary")
	if err != nil {
		t.Fatalf("show --summary: %v", err)
	}
	if !strings.Contains(out, "[#1 USER") || !strings.Contains(out, "[#6 ASSISTANT") || strings.Contains(out, "[#4 ") {
		t.Fatalf("unexpected --summary output:\n%s", out)
	}
	if _, err := runCmd("show", "ctx-1", "--summary", "--tail", "2"); err == nil {
		t.Fatal("expected --summary with --tail to fail")
	}

	// Narrow ranges include tool calls unless --tools=false.
	out, err = runCmd("show", "ctx-1", "--from", "2", "--to", "4")
	if err != nil {
		t.Fatalf("show range: %v", err)
	}
	if !strings.Contains(out, "[#3 TOOL") {
		t.Fatalf("expected tool call in a narrow range:\n%s", out)
	}
	out, err = runCmd("show", "ctx-1", "--from", "2", "--to", "4", "--tools=false")
	if err != nil {
		t.Fatalf("show range no tools: %v", err)
	}
	if strings.Contains(out, "[#3 TOOL") {
		t.Fatalf("expected no tool call with --tools=false:\n%s", out)
	}
}
