package skill

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/danhper/isess/internal/config"
)

func TestManagerInstallStatusUninstall(t *testing.T) {
	home := t.TempDir()
	// Simulate claude and antigravity existing on this machine.
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".gemini"), 0o755); err != nil {
		t.Fatal(err)
	}

	mgr := &Manager{
		HomeDir: home,
		Getenv:  func(string) string { return "" },
		GOOS:    "linux",
		Content: []byte("# test skill v1\n"),
	}

	// Initial status: claude + antigravity detected, none installed.
	statuses := mgr.Status()
	if len(statuses) != 4 {
		t.Fatalf("expected 4 targets, got %d", len(statuses))
	}
	byAgent := map[string]TargetStatus{}
	for _, s := range statuses {
		byAgent[s.Agent] = s
	}
	if !byAgent["claude"].Detected || !byAgent["antigravity"].Detected {
		t.Fatalf("expected claude and antigravity detected: %+v", byAgent)
	}
	if byAgent["codex"].Detected || byAgent["cursor"].Detected {
		t.Fatalf("expected codex and cursor undetected: %+v", byAgent)
	}
	for _, s := range statuses {
		if s.State != StateNotInstalled {
			t.Fatalf("expected %s not installed, got %s", s.Agent, s.State)
		}
	}

	// Resolve aliases and install only claude + agy.
	targets, err := mgr.ResolveAgents([]string{"claude_code,agy"})
	if err != nil {
		t.Fatalf("ResolveAgents: %v", err)
	}
	if len(targets) != 2 || targets[0].ID != "claude" || targets[1].ID != "antigravity" {
		t.Fatalf("unexpected resolved targets: %+v", targets)
	}

	res, err := mgr.Install(targets)
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	for _, r := range res {
		if r.Action != "installed" {
			t.Fatalf("expected installed, got %+v", r)
		}
	}

	// Re-installing same content is a no-op ("unchanged").
	res, err = mgr.Install(targets)
	if err != nil {
		t.Fatalf("Install(repeat): %v", err)
	}
	for _, r := range res {
		if r.Action != "unchanged" {
			t.Fatalf("expected unchanged, got %+v", r)
		}
	}

	// Status should report installed for claude & antigravity, not installed for others.
	for _, s := range mgr.Status() {
		want := StateNotInstalled
		if s.Agent == "claude" || s.Agent == "antigravity" {
			want = StateInstalled
		}
		if s.State != want {
			t.Fatalf("agent %s state=%s, want %s", s.Agent, s.State, want)
		}
	}

	// Updating embedded content should mark them outdated until re-installed.
	mgr.Content = []byte("# test skill v2\n")
	for _, s := range mgr.Status() {
		if s.Agent == "claude" || s.Agent == "antigravity" {
			if s.State != StateOutdated {
				t.Fatalf("expected %s outdated, got %s", s.Agent, s.State)
			}
		}
	}
	res, err = mgr.Install(targets)
	if err != nil {
		t.Fatalf("Install(update): %v", err)
	}
	for _, r := range res {
		if r.Action != "updated" {
			t.Fatalf("expected updated, got %+v", r)
		}
	}

	// Uninstall claude only; antigravity should remain installed.
	claudeOnly, err := mgr.ResolveAgents([]string{"claude"})
	if err != nil {
		t.Fatal(err)
	}
	ures, err := mgr.Uninstall(claudeOnly)
	if err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	if len(ures) != 1 || ures[0].Action != "removed" {
		t.Fatalf("unexpected uninstall result: %+v", ures)
	}
	if _, err := os.Stat(claudeOnly[0].SkillDir); !os.IsNotExist(err) {
		t.Fatalf("expected empty skill dir to be removed, stat err=%v", err)
	}

	// Antigravity still installed.
	for _, s := range mgr.Status() {
		if s.Agent == "antigravity" && s.State != StateInstalled {
			t.Fatalf("expected antigravity still installed, got %s", s.State)
		}
		if s.Agent == "claude" && s.State != StateNotInstalled {
			t.Fatalf("expected claude not installed, got %s", s.State)
		}
	}
}

func TestManagerEnvOverridesAndSymlinkHandling(t *testing.T) {
	home := t.TempDir()
	customClaude := filepath.Join(home, "custom-claude")
	customCodex := filepath.Join(home, "custom-codex")
	env := map[string]string{
		"CLAUDE_CONFIG_DIR": customClaude,
		"CODEX_HOME":        customCodex,
	}
	mgr := &Manager{
		HomeDir: home,
		Getenv:  func(k string) string { return env[k] },
		GOOS:    "linux",
		Content: []byte("# skill\n"),
	}

	targets, err := mgr.ResolveAgents([]string{"claude", "codex"})
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(customClaude, "skills", "isess", "SKILL.md"); targets[0].SkillFile != want {
		t.Fatalf("claude SkillFile=%s, want %s", targets[0].SkillFile, want)
	}
	if want := filepath.Join(customCodex, "skills", "isess", "SKILL.md"); targets[1].SkillFile != want {
		t.Fatalf("codex SkillFile=%s, want %s", targets[1].SkillFile, want)
	}

	// Create an existing symlink at claude's SkillDir pointing to an external dir.
	extDir := filepath.Join(home, "external-skill")
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatal(err)
	}
	extFile := filepath.Join(extDir, "SKILL.md")
	if err := os.WriteFile(extFile, []byte("original external"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(targets[0].SkillDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(extDir, targets[0].SkillDir); err != nil {
		t.Fatal(err)
	}

	// Installing should replace the symlink without modifying external-skill/SKILL.md.
	if _, err := mgr.Install([]Target{targets[0]}); err != nil {
		t.Fatalf("Install over symlink: %v", err)
	}
	extAfter, err := os.ReadFile(extFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(extAfter) != "original external" {
		t.Fatalf("external target was mutated: %q", string(extAfter))
	}
	info, err := os.Lstat(targets[0].SkillDir)
	if err != nil || info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("expected regular dir after install over symlink, err=%v mode=%v", err, info.Mode())
	}

	// Uninstall over a symlink should remove only the symlink and leave external dir intact.
	if err := os.RemoveAll(targets[0].SkillDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(extDir, targets[0].SkillDir); err != nil {
		t.Fatal(err)
	}
	ures, err := mgr.Uninstall([]Target{targets[0]})
	if err != nil || len(ures) != 1 || ures[0].Action != "removed" {
		t.Fatalf("Uninstall symlink: res=%+v err=%v", ures, err)
	}
	if _, err := os.Stat(extFile); err != nil {
		t.Fatalf("external file should still exist after removing symlink: %v", err)
	}
}

func TestParseSelection(t *testing.T) {
	mgr := &Manager{HomeDir: t.TempDir(), Getenv: func(string) string { return "" }}
	choices := mgr.Targets()

	// Empty input uses defaults.
	got, canceled, err := mgr.ParseSelection("", choices, []int{0, 3})
	if err != nil || canceled || len(got) != 2 || got[0].ID != "claude" || got[1].ID != "antigravity" {
		t.Fatalf("default selection: got=%+v canceled=%v err=%v", got, canceled, err)
	}

	// Mixed numbers and aliases.
	got, canceled, err = mgr.ParseSelection("2, agy, 2", choices, nil)
	if err != nil || canceled || len(got) != 2 || got[0].ID != "codex" || got[1].ID != "antigravity" {
		t.Fatalf("mixed selection: got=%+v canceled=%v err=%v", got, canceled, err)
	}

	// All.
	got, canceled, err = mgr.ParseSelection("all", choices, nil)
	if err != nil || canceled || len(got) != 4 {
		t.Fatalf("all selection: got=%+v canceled=%v err=%v", got, canceled, err)
	}

	// Cancel.
	_, canceled, err = mgr.ParseSelection("q", choices, nil)
	if err != nil || !canceled {
		t.Fatalf("cancel selection: canceled=%v err=%v", canceled, err)
	}

	// Out of range & unknown.
	if _, _, err := mgr.ParseSelection("9", choices, nil); err == nil {
		t.Fatalf("expected error for out-of-range index")
	}
	if _, _, err := mgr.ParseSelection("unknown-agent", choices, nil); err == nil {
		t.Fatalf("expected error for unknown agent")
	}
}

func TestManagerMultiAccountSources(t *testing.T) {
	home := t.TempDir()
	workDir := filepath.Join(home, ".claude")
	personalDir := filepath.Join(home, ".claude.personal")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(personalDir, 0o755); err != nil {
		t.Fatal(err)
	}

	mgr := &Manager{
		HomeDir: home,
		Getenv:  func(string) string { return "" },
		GOOS:    "linux",
		Content: []byte("# multi-account skill\n"),
		Sources: []config.SourceConfig{
			{Agent: "claude", Name: "work", Paths: []string{workDir}},
			{Agent: "claude", Name: "personal", Paths: []string{personalDir}},
			{Agent: "antigravity", Name: "work", Paths: []string{
				filepath.Join(home, ".gemini", "antigravity"),
				filepath.Join(home, ".gemini", "antigravity-cli"),
				filepath.Join(home, ".config", "orca", "agy-sessions", "deadbeef"),
			}},
		},
	}

	// Only configured sources should be returned: claude (2) + antigravity (1 deduplicated skill file) = 3.
	targets := mgr.Targets()
	if len(targets) != 3 {
		t.Fatalf("expected 3 targets (configured sources only), got %d: %+v", len(targets), targets)
	}
	if targets[0].ID != "claude/work" || targets[1].ID != "claude/personal" {
		t.Fatalf("unexpected claude targets: %+v", targets[:2])
	}
	// Both antigravity and antigravity-cli under ~/.gemini should collapse into one ~/.gemini/config skill target.
	agyTarget := targets[2]
	if agyTarget.ID != "antigravity/work" || agyTarget.SkillFile != filepath.Join(home, ".gemini", "config", "skills", "isess", "SKILL.md") {
		t.Fatalf("unexpected antigravity target: %+v", agyTarget)
	}

	// Resolving "claude" should match both accounts.
	both, err := mgr.ResolveAgents([]string{"claude"})
	if err != nil {
		t.Fatalf("ResolveAgents(claude): %v", err)
	}
	if len(both) != 2 || both[0].ID != "claude/work" || both[1].ID != "claude/personal" {
		t.Fatalf("expected both claude accounts, got %+v", both)
	}

	// Resolving "claude/personal" should match only the personal account.
	one, err := mgr.ResolveAgents([]string{"claude/personal"})
	if err != nil {
		t.Fatalf("ResolveAgents(claude/personal): %v", err)
	}
	if len(one) != 1 || one[0].SkillFile != filepath.Join(personalDir, "skills", "isess", "SKILL.md") {
		t.Fatalf("unexpected single-account target: %+v", one)
	}

	res, err := mgr.Install(both)
	if err != nil {
		t.Fatalf("Install(both): %v", err)
	}
	if len(res) != 2 || res[0].Action != "installed" || res[1].Action != "installed" {
		t.Fatalf("unexpected install results: %+v", res)
	}
	for _, p := range []string{
		filepath.Join(workDir, "skills", "isess", "SKILL.md"),
		filepath.Join(personalDir, "skills", "isess", "SKILL.md"),
	} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("expected installed skill at %s: %v", p, err)
		}
	}
}

func TestManagerOrcaAgyContainerSharesGeminiTarget(t *testing.T) {
	home := t.TempDir()
	container := filepath.Join(home, ".config", "orca", "agy-sessions")
	if err := os.MkdirAll(container, 0o755); err != nil {
		t.Fatal(err)
	}
	mgr := &Manager{
		HomeDir: home,
		Getenv:  func(string) string { return "" },
		GOOS:    "linux",
		Content: []byte("# skill\n"),
		Sources: []config.SourceConfig{
			{Agent: "antigravity", Paths: []string{filepath.Join(home, ".gemini", "antigravity"), container}},
		},
	}
	targets := mgr.Targets()
	if len(targets) != 1 || targets[0].SkillFile != filepath.Join(home, ".gemini", "config", "skills", "isess", "SKILL.md") {
		t.Fatalf("expected only the ~/.gemini/config target, got %+v", targets)
	}
}

func TestManagerDetectsLinuxLocalShareOrcaAgyContainer(t *testing.T) {
	home := t.TempDir()
	container := filepath.Join(home, ".local", "share", "orca", "agy-sessions")
	if err := os.MkdirAll(container, 0o755); err != nil {
		t.Fatal(err)
	}
	mgr := &Manager{
		HomeDir: home,
		Getenv:  func(string) string { return "" },
		GOOS:    "linux",
		Content: []byte("# skill\n"),
	}
	var found bool
	for _, st := range mgr.Status() {
		if st.Agent == "antigravity" {
			found = st.Detected
		}
	}
	if !found {
		t.Fatalf("expected antigravity to be detected via ~/.local/share/orca/agy-sessions")
	}
}
