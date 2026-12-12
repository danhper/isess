package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"text/tabwriter"

	"github.com/danhper/isess/internal/config"
	"github.com/danhper/isess/internal/daemon"
	"github.com/danhper/isess/internal/skill"
	"github.com/danhper/isess/internal/store"
	"github.com/danhper/isess/internal/update"
	"github.com/spf13/cobra"
)

type selfUpdateOptions struct {
	check         bool
	targetVersion string
	prerelease    bool
	force         bool
	skipSkills    bool
	skipService   bool
	asJSON        bool

	// Internal flags used when handing off post-update steps to the newly
	// installed binary so it applies its own embedded SKILL.md, service
	// templates, and DB schema migrations.
	postUpdate    bool
	binaryUpdated bool
}

type selfUpdateDeps struct {
	currentVersion func() string
	goos           string
	goarch         string
	executable     func() (string, error)
	newClient      func(currentVersion string) *update.Client
	skillManager   func(cfg config.Config) (*skill.Manager, error)
	inspectService func(binPath, configPath, logDir string) (daemon.ServiceUpdateResult, error)
	syncService    func(binPath, configPath, logDir string, binaryUpdated bool) (daemon.ServiceUpdateResult, error)
	installService func(binPath, configPath, logDir string) (string, error)
	isInteractive  func(cmd *cobra.Command) bool
	runCommand     func(ctx context.Context, binPath string, args ...string) (stdout, stderr []byte, err error)
}

func defaultSelfUpdateDeps() selfUpdateDeps {
	return selfUpdateDeps{
		currentVersion: version,
		goos:           runtime.GOOS,
		goarch:         runtime.GOARCH,
		executable:     os.Executable,
		newClient:      update.NewClient,
		skillManager:   skill.ManagerForConfig,
		inspectService: daemon.InspectService,
		syncService:    daemon.SyncService,
		installService: daemon.InstallService,
		isInteractive:  isInteractiveInput,
		runCommand: func(ctx context.Context, binPath string, args ...string) ([]byte, []byte, error) {
			cmd := exec.CommandContext(ctx, binPath, args...)
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			err := cmd.Run()
			return stdout.Bytes(), stderr.Bytes(), err
		},
	}
}

type postUpdateReport struct {
	Skills     []skill.ActionResult        `json:"skills,omitempty"`
	Service    *daemon.ServiceUpdateResult `json:"service,omitempty"`
	DBMigrated bool                        `json:"db_migrated,omitempty"`
	Warnings   []string                    `json:"warnings,omitempty"`
	Errors     []string                    `json:"errors,omitempty"`
}

type selfUpdateReport struct {
	CurrentVersion  string                      `json:"current_version"`
	TargetVersion   string                      `json:"target_version"`
	ReleaseURL      string                      `json:"release_url,omitempty"`
	BinaryPath      string                      `json:"binary_path,omitempty"`
	Status          string                      `json:"status"`
	UpdateAvailable bool                        `json:"update_available"`
	BinaryUpdated   bool                        `json:"binary_updated"`
	Skills          []skill.ActionResult        `json:"skills,omitempty"`
	SkillStatuses   []skill.TargetStatus        `json:"skill_statuses,omitempty"`
	Service         *daemon.ServiceUpdateResult `json:"service,omitempty"`
	DBMigrated      bool                        `json:"db_migrated,omitempty"`
	Warnings        []string                    `json:"warnings,omitempty"`
	Errors          []string                    `json:"errors,omitempty"`
}

func newSelfUpdateCmd(flags *appFlags) *cobra.Command {
	return newSelfUpdateCmdWithDeps(flags, defaultSelfUpdateDeps())
}

func newSelfUpdateCmdWithDeps(flags *appFlags, deps selfUpdateDeps) *cobra.Command {
	opts := &selfUpdateOptions{}

	cmd := &cobra.Command{
		Use:     "self-update",
		Aliases: []string{"update"},
		Short:   "Update isess to the latest release and refresh installed skills and service",
		Long: "Download and verify the latest isess release from GitHub Releases,\n" +
			"atomically replace the current binary, and automatically refresh:\n" +
			"  - already-installed coding agent skills (SKILL.md)\n" +
			"  - the installed OS background service (launchd plist / systemd unit) and restart it\n" +
			"  - any SQLite schema migrations on the local database\n\n" +
			"Use --check to inspect available updates without making any changes.",
		Example: "  isess self-update\n" +
			"  isess self-update --check\n" +
			"  isess self-update --version v0.2.2\n" +
			"  isess self-update --prerelease\n" +
			"  isess self-update --skip-service",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSelfUpdate(cmd, flags, opts, deps)
		},
	}

	cmd.Flags().BoolVar(&opts.check, "check", false, "check for updates without downloading or modifying anything")
	cmd.Flags().StringVar(&opts.targetVersion, "version", "", "install a specific release version (e.g. v0.2.2)")
	cmd.Flags().BoolVar(&opts.prerelease, "prerelease", false, "include prerelease versions when resolving the latest release")
	cmd.Flags().BoolVar(&opts.force, "force", false, "reinstall even if already at the target version")
	cmd.Flags().BoolVar(&opts.skipSkills, "skip-skills", false, "do not update installed agent skills")
	cmd.Flags().BoolVar(&opts.skipService, "skip-service", false, "do not update or restart the background service")
	cmd.Flags().BoolVar(&opts.asJSON, "json", false, "output JSON")

	cmd.Flags().BoolVar(&opts.postUpdate, "post-update", false, "internal: apply post-update tasks with the current binary")
	cmd.Flags().BoolVar(&opts.binaryUpdated, "binary-updated", false, "internal: indicate the binary was just replaced")
	_ = cmd.Flags().MarkHidden("post-update")
	_ = cmd.Flags().MarkHidden("binary-updated")

	return cmd
}

func runSelfUpdate(cmd *cobra.Command, flags *appFlags, opts *selfUpdateOptions, deps selfUpdateDeps) error {
	if opts.postUpdate {
		return runPostUpdateCmd(cmd, flags, opts, deps)
	}
	if opts.targetVersion != "" && opts.prerelease {
		return fmt.Errorf("cannot combine --version with --prerelease")
	}

	ctx := cmd.Context()
	curVer := deps.currentVersion()
	client := deps.newClient(curVer)

	rel, err := client.ResolveRelease(ctx, opts.targetVersion, opts.prerelease)
	if err != nil {
		return err
	}

	outcome := update.EvaluateUpdate(curVer, rel.TagName, opts.targetVersion != "", opts.force)

	exePath, exeErr := deps.executable()
	report := selfUpdateReport{
		CurrentVersion:  curVer,
		TargetVersion:   rel.TagName,
		ReleaseURL:      rel.HTMLURL,
		BinaryPath:      exePath,
		Status:          outcome.Status,
		UpdateAvailable: outcome.UpdateNeeded,
	}

	if opts.check {
		if cfg, cerr := loadConfigReadOnly(flags); cerr == nil {
			if !opts.skipSkills {
				if mgr, merr := deps.skillManager(cfg); merr == nil {
					report.SkillStatuses = mgr.Status()
				}
			}
			if !opts.skipService && exeErr == nil {
				if svcRes, serr := deps.inspectService(exePath, flags.configPath, filepath.Dir(cfg.DBPath)); serr == nil {
					report.Service = &svcRes
				}
			}
		}
		return writeSelfUpdateOutput(cmd.OutOrStdout(), report, opts.asJSON, true)
	}

	if exeErr != nil {
		return fmt.Errorf("resolving current executable path: %w", exeErr)
	}

	if outcome.UpdateNeeded {
		targetPath, err := update.ResolveTargetBinary(exePath)
		if err != nil {
			return err
		}
		report.BinaryPath = targetPath

		if err := client.DownloadAndInstall(ctx, rel, deps.goos, deps.goarch, targetPath); err != nil {
			return err
		}
		report.BinaryUpdated = true
		report.Status = "updated"

		postRep, postErr := invokeNewBinaryPostUpdate(ctx, exePath, flags, opts, deps)
		mergePostUpdateReport(&report, postRep)
		if postErr != nil {
			report.Errors = append(report.Errors, postErr.Error())
		}
	} else {
		// Binary is already at the desired version (or newer than latest),
		// but still refresh any outdated installed skills or service definition.
		postRep := runPostUpdateLocal(flags, opts, deps, exePath, false)
		mergePostUpdateReport(&report, postRep)
	}

	if !opts.skipService && !opts.asJSON && report.Service != nil && report.Service.Customized {
		interactive := deps.isInteractive != nil && deps.isInteractive(cmd)
		if interactive {
			maybeOverwriteCustomizedService(ctx, cmd, exePath, flags, &report, deps)
		}
	}

	if err := writeSelfUpdateOutput(cmd.OutOrStdout(), report, opts.asJSON, false); err != nil {
		return err
	}
	if len(report.Errors) > 0 {
		return fmt.Errorf("post-update completed with errors: %s", strings.Join(report.Errors, "; "))
	}
	return nil
}

func maybeOverwriteCustomizedService(
	ctx context.Context,
	cmd *cobra.Command,
	exePath string,
	flags *appFlags,
	report *selfUpdateReport,
	deps selfUpdateDeps,
) {
	svc := report.Service
	out := cmd.OutOrStdout()
	if svc.Unparseable {
		fmt.Fprintf(out, "Service file %s could not be parsed (e.g. binary plist or custom format).\n", svc.ServicePath)
		fmt.Fprintln(out, "Existing --config and log paths could not be read; overwriting will use default paths.")
	} else {
		fmt.Fprintf(out, "Service file %s has local modifications.\n", svc.ServicePath)
	}
	fmt.Fprint(out, "Overwrite it with the updated default template? [y/N]: ")

	reader := bufio.NewReader(cmd.InOrStdin())
	line, err := reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return
	}
	ans := strings.ToLower(strings.TrimSpace(line))
	if ans != "y" && ans != "yes" {
		return
	}

	cfgPath := flags.configPath
	if cfgPath == "" {
		cfgPath = svc.ConfigPath
	}

	if report.BinaryUpdated {
		var args []string
		if cfgPath != "" {
			args = append(args, "--config", cfgPath)
		}
		if flags.dbPath != "" {
			args = append(args, "--db", flags.dbPath)
		}
		args = append(args, "service", "install")
		_, stderr, rerr := deps.runCommand(ctx, exePath, args...)
		if rerr != nil {
			report.Errors = append(report.Errors, fmt.Sprintf("overwriting background service: %s", nonEmpty(strings.TrimSpace(string(stderr)), rerr.Error())))
			return
		}
		svc.Action = "updated"
		svc.Customized = false
		svc.Unparseable = false
		svc.Note = ""
		return
	}

	cfg, cerr := flags.loadConfig()
	if cerr != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("loading config to update service: %v", cerr))
		return
	}
	installSvc := deps.installService
	if installSvc == nil {
		installSvc = daemon.InstallService
	}
	svcPath, ierr := installSvc(exePath, cfgPath, filepath.Dir(cfg.DBPath))
	if ierr != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("overwriting background service: %v", ierr))
		return
	}
	svc.ServicePath = svcPath
	svc.Action = "updated"
	svc.Customized = false
	svc.Unparseable = false
	svc.Note = ""
}

func runPostUpdateCmd(cmd *cobra.Command, flags *appFlags, opts *selfUpdateOptions, deps selfUpdateDeps) error {
	exePath, err := deps.executable()
	if err != nil {
		return fmt.Errorf("resolving current executable path: %w", err)
	}
	rep := runPostUpdateLocal(flags, opts, deps, exePath, opts.binaryUpdated)
	out := cmd.OutOrStdout()
	if opts.asJSON {
		if err := writeJSON(out, rep); err != nil {
			return err
		}
	} else {
		printPostUpdateSummary(out, rep.Skills, rep.Service, rep.DBMigrated, rep.Warnings)
	}
	if len(rep.Errors) > 0 {
		return errors.New(strings.Join(rep.Errors, "; "))
	}
	return nil
}

func runPostUpdateLocal(flags *appFlags, opts *selfUpdateOptions, deps selfUpdateDeps, exePath string, binaryUpdated bool) postUpdateReport {
	var rep postUpdateReport

	cfg, err := flags.loadConfig()
	if err != nil {
		rep.Errors = append(rep.Errors, fmt.Sprintf("loading config: %v", err))
		return rep
	}

	// 1. Apply any SQLite schema migrations if the local DB already exists.
	if _, statErr := os.Stat(cfg.DBPath); statErr == nil {
		if lk, lerr := acquireWriteLock(cfg); lerr != nil {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("skipped DB schema check (could not acquire lock: %v)", lerr))
		} else {
			if st, serr := store.Open(cfg.DBPath); serr != nil {
				rep.Errors = append(rep.Errors, fmt.Sprintf("migrating local DB %s: %v", cfg.DBPath, serr))
			} else {
				_ = st.Close()
				rep.DBMigrated = true
			}
			lk.Release()
		}
	}

	// 2. Refresh already-installed agent skills whose SKILL.md is outdated.
	if !opts.skipSkills {
		mgr, merr := deps.skillManager(cfg)
		if merr != nil {
			rep.Errors = append(rep.Errors, fmt.Sprintf("initializing skill manager: %v", merr))
		} else {
			statuses := mgr.Status()
			targets := mgr.Targets()
			var outdatedTargets []skill.Target
			outdatedIdx := make(map[string]bool)
			for i, st := range statuses {
				if st.State == skill.StateOutdated {
					outdatedTargets = append(outdatedTargets, targets[i])
					outdatedIdx[st.Agent] = true
				}
			}

			updatedByAgent := make(map[string]skill.ActionResult)
			if len(outdatedTargets) > 0 {
				results, ierr := mgr.Install(outdatedTargets)
				for _, r := range results {
					updatedByAgent[r.Agent] = r
				}
				if ierr != nil {
					rep.Errors = append(rep.Errors, fmt.Sprintf("updating installed skills: %v", ierr))
				}
			}

			for _, st := range statuses {
				if r, ok := updatedByAgent[st.Agent]; ok {
					rep.Skills = append(rep.Skills, r)
				} else if st.State == skill.StateInstalled {
					rep.Skills = append(rep.Skills, skill.ActionResult{
						Agent:       st.Agent,
						Account:     st.Account,
						DisplayName: st.DisplayName,
						SkillFile:   st.SkillFile,
						Action:      "unchanged",
					})
				} else if outdatedIdx[st.Agent] {
					// Install failed before reaching this target.
					rep.Skills = append(rep.Skills, skill.ActionResult{
						Agent:       st.Agent,
						Account:     st.Account,
						DisplayName: st.DisplayName,
						SkillFile:   st.SkillFile,
						Action:      "outdated",
					})
				}
			}
		}
	}

	// 3. Update and/or restart an installed OS background service.
	if !opts.skipService {
		svcRes, serr := deps.syncService(exePath, flags.configPath, filepath.Dir(cfg.DBPath), binaryUpdated)
		rep.Service = &svcRes
		if serr != nil {
			rep.Errors = append(rep.Errors, fmt.Sprintf("updating background service: %v", serr))
		}
	}

	return rep
}

func invokeNewBinaryPostUpdate(ctx context.Context, binPath string, flags *appFlags, opts *selfUpdateOptions, deps selfUpdateDeps) (postUpdateReport, error) {
	args := []string{"self-update", "--post-update", "--binary-updated", "--json"}
	if flags.configPath != "" {
		args = append(args, "--config", flags.configPath)
	}
	if flags.dbPath != "" {
		args = append(args, "--db", flags.dbPath)
	}
	if opts.skipSkills {
		args = append(args, "--skip-skills")
	}
	if opts.skipService {
		args = append(args, "--skip-service")
	}

	stdout, stderr, err := deps.runCommand(ctx, binPath, args...)
	if len(bytes.TrimSpace(stdout)) > 0 {
		var rep postUpdateReport
		if jerr := json.Unmarshal(stdout, &rep); jerr == nil {
			if err != nil && len(rep.Errors) == 0 {
				msg := strings.TrimSpace(string(stderr))
				if msg == "" {
					msg = err.Error()
				}
				rep.Errors = append(rep.Errors, msg)
			}
			return rep, nil
		}
	}

	if err != nil && isUnsupportedPostUpdateError(stderr, err) {
		return fallbackLegacyPostUpdate(ctx, binPath, flags, opts, deps), nil
	}
	if err != nil {
		msg := strings.TrimSpace(string(stderr))
		if msg != "" {
			return postUpdateReport{}, fmt.Errorf("post-update hook failed: %s (%w)", msg, err)
		}
		return postUpdateReport{}, fmt.Errorf("post-update hook failed: %w", err)
	}
	return postUpdateReport{}, nil
}

func isUnsupportedPostUpdateError(stderr []byte, err error) bool {
	combined := strings.ToLower(string(stderr) + " " + err.Error())
	return strings.Contains(combined, "unknown command") || strings.Contains(combined, "unknown flag")
}

// fallbackLegacyPostUpdate handles post-update steps when downgrading to an
// older isess release that predates `self-update --post-update`.
func fallbackLegacyPostUpdate(ctx context.Context, binPath string, flags *appFlags, opts *selfUpdateOptions, deps selfUpdateDeps) postUpdateReport {
	var rep postUpdateReport
	baseArgs := func(sub ...string) []string {
		var a []string
		if flags.configPath != "" {
			a = append(a, "--config", flags.configPath)
		}
		if flags.dbPath != "" {
			a = append(a, "--db", flags.dbPath)
		}
		return append(a, sub...)
	}

	if !opts.skipSkills {
		stdout, stderr, err := deps.runCommand(ctx, binPath, baseArgs("skill", "status", "--json")...)
		if err != nil {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("could not inspect skills with target version: %s", nonEmpty(strings.TrimSpace(string(stderr)), err.Error())))
		} else {
			var statuses []skill.TargetStatus
			if jerr := json.Unmarshal(stdout, &statuses); jerr == nil {
				var outdated []string
				for _, st := range statuses {
					if st.State == skill.StateOutdated {
						outdated = append(outdated, st.Agent)
					} else if st.State == skill.StateInstalled {
						rep.Skills = append(rep.Skills, skill.ActionResult{
							Agent:       st.Agent,
							Account:     st.Account,
							DisplayName: st.DisplayName,
							SkillFile:   st.SkillFile,
							Action:      "unchanged",
						})
					}
				}
				if len(outdated) > 0 {
					instOut, instErr, ierr := deps.runCommand(ctx, binPath, baseArgs("skill", "install", "--agent", strings.Join(outdated, ","), "--json")...)
					if ierr != nil {
						rep.Errors = append(rep.Errors, fmt.Sprintf("updating skills: %s", nonEmpty(strings.TrimSpace(string(instErr)), ierr.Error())))
					} else {
						var results []skill.ActionResult
						if json.Unmarshal(instOut, &results) == nil {
							rep.Skills = append(rep.Skills, results...)
						}
					}
				}
			}
		}
	}

	if !opts.skipService {
		statusOut, _, serr := deps.runCommand(ctx, binPath, baseArgs("service", "status")...)
		if serr == nil {
			statusText := strings.TrimSpace(string(statusOut))
			if strings.HasPrefix(statusText, "not installed") {
				rep.Service = &daemon.ServiceUpdateResult{Installed: false, Action: "not installed"}
			} else if statusText != "" && statusText != "unsupported" {
				_, rErr, err := deps.runCommand(ctx, binPath, baseArgs("service", "restart")...)
				if err != nil {
					rep.Service = &daemon.ServiceUpdateResult{Installed: true, Action: "outdated"}
					rep.Errors = append(rep.Errors, fmt.Sprintf("restarting background service: %s", nonEmpty(strings.TrimSpace(string(rErr)), err.Error())))
				} else {
					rep.Service = &daemon.ServiceUpdateResult{Installed: true, Action: "restarted"}
				}
			}
		}
	}

	return rep
}

func mergePostUpdateReport(dst *selfUpdateReport, src postUpdateReport) {
	dst.Skills = src.Skills
	dst.Service = src.Service
	dst.DBMigrated = src.DBMigrated
	dst.Warnings = append(dst.Warnings, src.Warnings...)
	dst.Errors = append(dst.Errors, src.Errors...)
}

func loadConfigReadOnly(flags *appFlags) (config.Config, error) {
	cfgPath := flags.configPath
	if cfgPath == "" {
		cfgPath = config.DefaultConfigPath()
	} else {
		cfgPath = config.ExpandPath(cfgPath)
	}
	if _, err := os.Stat(cfgPath); errors.Is(err, os.ErrNotExist) {
		cfg := config.Default()
		if flags.dbPath != "" {
			cfg.DBPath = config.ExpandPath(flags.dbPath)
		}
		return cfg, nil
	}
	return flags.loadConfig()
}

func writeSelfUpdateOutput(out io.Writer, rep selfUpdateReport, asJSON, checkOnly bool) error {
	if asJSON {
		return writeJSON(out, rep)
	}

	if checkOnly {
		fmt.Fprintf(out, "Current:   %s\n", rep.CurrentVersion)
		if rep.ReleaseURL != "" {
			fmt.Fprintf(out, "Latest:    %s (%s)\n", rep.TargetVersion, rep.ReleaseURL)
		} else {
			fmt.Fprintf(out, "Latest:    %s\n", rep.TargetVersion)
		}
		fmt.Fprintf(out, "Status:    %s\n", rep.Status)
		if rep.Service != nil {
			if rep.Service.Installed {
				note := ""
				if rep.Service.Note != "" {
					note = " — " + rep.Service.Note
				}
				fmt.Fprintf(out, "Service:   installed (%s)%s\n", rep.Service.Action, note)
			} else {
				fmt.Fprintf(out, "Service:   %s\n", rep.Service.Action)
			}
		}
		if len(rep.SkillStatuses) > 0 {
			fmt.Fprintf(out, "Skills:    %s\n", formatSkillStatusSummary(rep.SkillStatuses))
		}
		if rep.UpdateAvailable {
			fmt.Fprintf(out, "\nRun `isess self-update` to install %s.\n", rep.TargetVersion)
		}
		return nil
	}

	if rep.BinaryUpdated {
		fmt.Fprintf(out, "Updated isess: %s -> %s (%s)\n", rep.CurrentVersion, rep.TargetVersion, rep.BinaryPath)
	} else if rep.Status == "newer than latest" {
		fmt.Fprintf(out, "isess %s is newer than latest release %s (use --force to reinstall).\n", rep.CurrentVersion, rep.TargetVersion)
	} else {
		fmt.Fprintf(out, "isess is already up to date (%s).\n", rep.CurrentVersion)
	}

	printPostUpdateSummary(out, rep.Skills, rep.Service, rep.DBMigrated, rep.Warnings)
	return nil
}

func printPostUpdateSummary(out io.Writer, skillsRes []skill.ActionResult, svc *daemon.ServiceUpdateResult, dbMigrated bool, warnings []string) {
	if len(skillsRes) > 0 {
		var changed []skill.ActionResult
		var unchanged []string
		for _, r := range skillsRes {
			if r.Action == "unchanged" {
				unchanged = append(unchanged, r.Agent)
			} else {
				changed = append(changed, r)
			}
		}
		if len(changed) > 0 {
			fmt.Fprintln(out, "Skills:")
			tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
			for _, r := range changed {
				fmt.Fprintf(tw, "  %s\t%s\t%s\n", r.Action, r.Agent, r.SkillFile)
			}
			_ = tw.Flush()
		}
		if len(unchanged) > 0 && len(changed) == 0 {
			fmt.Fprintf(out, "Skills:    up to date (%s)\n", strings.Join(unchanged, ", "))
		}
	}

	if svc != nil {
		switch svc.Action {
		case "updated", "restarted":
			suffix := ""
			if svc.Note != "" {
				suffix = " — " + svc.Note + " (run `isess service install` to replace with the default template)"
			}
			if svc.ServicePath != "" {
				fmt.Fprintf(out, "Service:   %s (%s)%s\n", svc.Action, svc.ServicePath, suffix)
			} else {
				fmt.Fprintf(out, "Service:   %s%s\n", svc.Action, suffix)
			}
		case "customized":
			note := svc.Note
			if note == "" {
				note = "service file has local modifications; left unchanged"
			}
			fmt.Fprintf(out, "Service:   customized (%s) — %s (run `isess service install` to replace with the default template)\n", svc.ServicePath, note)
		case "skipped":
			fmt.Fprintf(out, "Service:   skipped (%s)\n", svc.Note)
		case "up to date":
			fmt.Fprintf(out, "Service:   up to date (%s)\n", svc.ServicePath)
		}
	}

	for _, w := range warnings {
		fmt.Fprintf(out, "warn: %s\n", w)
	}
}
