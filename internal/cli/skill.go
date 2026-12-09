package cli

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/danhper/indexed-sessions/internal/skill"
	"github.com/danhper/indexed-sessions/skills"
	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"
)

func newSkillCmd(flags *appFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "skill",
		Short: "Install, inspect, or uninstall the isess agent skill (SKILL.md)",
	}
	cmd.AddCommand(
		newSkillInstallCmd(flags),
		newSkillUninstallCmd(flags),
		newSkillStatusCmd(flags),
		newSkillPrintCmd(),
	)
	return cmd
}

func skillManagerFromFlags(flags *appFlags) (*skill.Manager, error) {
	if flags != nil {
		cfg, err := flags.loadConfig()
		if err != nil {
			return nil, err
		}
		return skill.ManagerForConfig(cfg)
	}
	return skill.DefaultManager()
}

func newSkillInstallCmd(flags *appFlags) *cobra.Command {
	var agents []string
	var all, asJSON bool

	cmd := &cobra.Command{
		Use:   "install [agents...]",
		Short: "Install or update the isess SKILL.md for selected coding agents",
		Long: "Install or update the embedded isess SKILL.md for coding agents\n" +
			"(claude, codex, cursor, antigravity, or <agent>/<account>).\n\n" +
			"When run interactively without --agent or --all, prompts to select\n" +
			"which agents to install the skill for.",
		RunE: func(cmd *cobra.Command, args []string) error {
			mgr, err := skillManagerFromFlags(flags)
			if err != nil {
				return err
			}
			return runSkillInstall(cmd, mgr, append(agents, args...), all, asJSON)
		},
	}
	cmd.Flags().StringSliceVarP(&agents, "agent", "a", nil, "agents to install for (claude, codex, cursor, antigravity, <agent>/<account>, or all)")
	cmd.Flags().BoolVar(&all, "all", false, "install for all supported agents")
	cmd.Flags().BoolVar(&asJSON, "json", false, "output JSON")
	return cmd
}

func runSkillInstall(cmd *cobra.Command, mgr *skill.Manager, requested []string, all, asJSON bool) error {
	if all && len(requested) > 0 {
		return fmt.Errorf("cannot combine --all with explicit agent names")
	}

	var targets []skill.Target
	var err error
	switch {
	case all:
		targets = mgr.Targets()
	case len(requested) > 0:
		targets, err = mgr.ResolveAgents(requested)
		if err != nil {
			return err
		}
	default:
		statuses := mgr.Status()
		allTargets := mgr.Targets()
		var defaultIdx []int
		for i, st := range statuses {
			if st.Detected {
				defaultIdx = append(defaultIdx, i)
			}
		}

		if isInteractiveInput(cmd) {
			var canceled bool
			targets, canceled, err = promptSkillSelection(
				cmd, mgr, allTargets, statuses, defaultIdx,
				"Select agents to install the `isess` skill for:",
				"detected",
			)
			if err != nil {
				return err
			}
			if canceled || len(targets) == 0 {
				fmt.Fprintln(ensureStdout(cmd), "Canceled.")
				return nil
			}
		} else {
			for _, idx := range defaultIdx {
				targets = append(targets, allTargets[idx])
			}
			if len(targets) == 0 {
				return fmt.Errorf("no supported coding agents detected; pass --agent <claude,codex,cursor,antigravity> or --all")
			}
		}
	}

	results, err := mgr.Install(targets)
	if err != nil {
		return err
	}
	out := ensureStdout(cmd)
	if asJSON {
		return writeJSON(out, results)
	}
	return printSkillActionResults(out, results)
}

func newSkillUninstallCmd(flags *appFlags) *cobra.Command {
	var agents []string
	var all, asJSON bool

	cmd := &cobra.Command{
		Use:   "uninstall [agents...]",
		Short: "Remove the isess SKILL.md from selected coding agents",
		RunE: func(cmd *cobra.Command, args []string) error {
			mgr, err := skillManagerFromFlags(flags)
			if err != nil {
				return err
			}
			return runSkillUninstall(cmd, mgr, append(agents, args...), all, asJSON)
		},
	}
	cmd.Flags().StringSliceVarP(&agents, "agent", "a", nil, "agents to uninstall from (claude, codex, cursor, antigravity, <agent>/<account>, or all)")
	cmd.Flags().BoolVar(&all, "all", false, "uninstall from all supported agents")
	cmd.Flags().BoolVar(&asJSON, "json", false, "output JSON")
	return cmd
}

func runSkillUninstall(cmd *cobra.Command, mgr *skill.Manager, requested []string, all, asJSON bool) error {
	if all && len(requested) > 0 {
		return fmt.Errorf("cannot combine --all with explicit agent names")
	}

	var targets []skill.Target
	var err error
	switch {
	case all:
		targets = mgr.Targets()
	case len(requested) > 0:
		targets, err = mgr.ResolveAgents(requested)
		if err != nil {
			return err
		}
	default:
		statuses := mgr.Status()
		allTargets := mgr.Targets()
		var installedTargets []skill.Target
		var installedStatuses []skill.TargetStatus
		var defaultIdx []int
		for i, st := range statuses {
			if st.State != skill.StateNotInstalled {
				defaultIdx = append(defaultIdx, len(installedTargets))
				installedTargets = append(installedTargets, allTargets[i])
				installedStatuses = append(installedStatuses, st)
			}
		}
		if len(installedTargets) == 0 {
			out := ensureStdout(cmd)
			if asJSON {
				return writeJSON(out, []skill.ActionResult{})
			}
			fmt.Fprintln(out, "No installed isess skills found.")
			return nil
		}
		if isInteractiveInput(cmd) {
			var canceled bool
			targets, canceled, err = promptSkillSelection(
				cmd, mgr, installedTargets, installedStatuses, defaultIdx,
				"Select agents to uninstall the `isess` skill from:",
				"all installed",
			)
			if err != nil {
				return err
			}
			if canceled || len(targets) == 0 {
				fmt.Fprintln(ensureStdout(cmd), "Canceled.")
				return nil
			}
		} else {
			targets = installedTargets
		}
	}

	results, err := mgr.Uninstall(targets)
	if err != nil {
		return err
	}
	out := ensureStdout(cmd)
	if asJSON {
		return writeJSON(out, results)
	}
	return printSkillActionResults(out, results)
}

func newSkillStatusCmd(flags *appFlags) *cobra.Command {
	var asJSON bool

	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show isess skill installation status for each supported agent",
		RunE: func(cmd *cobra.Command, args []string) error {
			mgr, err := skillManagerFromFlags(flags)
			if err != nil {
				return err
			}
			return runSkillStatus(cmd, mgr, asJSON)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "output JSON")
	return cmd
}

func runSkillStatus(cmd *cobra.Command, mgr *skill.Manager, asJSON bool) error {
	statuses := mgr.Status()
	out := ensureStdout(cmd)
	if asJSON {
		return writeJSON(out, statuses)
	}
	tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "AGENT\tSTATUS\tDETECTED\tPATH")
	for _, st := range statuses {
		det := "no"
		if st.Detected {
			det = "yes"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", st.Agent, st.State, det, st.SkillFile)
	}
	return tw.Flush()
}

func newSkillPrintCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "print",
		Short: "Print the embedded isess SKILL.md document to stdout",
		RunE: func(cmd *cobra.Command, args []string) error {
			_, err := ensureStdout(cmd).Write(skills.SkillMD)
			return err
		},
	}
}

func promptSkillSelection(
	cmd *cobra.Command,
	mgr *skill.Manager,
	choices []skill.Target,
	statuses []skill.TargetStatus,
	defaultIdx []int,
	heading string,
	defaultLabel string,
) ([]skill.Target, bool, error) {
	in := cmd.InOrStdin()
	if in == nil {
		in = os.Stdin
	}
	return promptSkillSelectionReader(ensureStdout(cmd), bufio.NewReader(in), mgr, choices, statuses, defaultIdx, heading, defaultLabel)
}

func promptSkillSelectionReader(
	out io.Writer,
	reader *bufio.Reader,
	mgr *skill.Manager,
	choices []skill.Target,
	statuses []skill.TargetStatus,
	defaultIdx []int,
	heading string,
	defaultLabel string,
) ([]skill.Target, bool, error) {
	readLine := func(prompt string) (string, error) {
		fmt.Fprint(out, prompt)
		line, err := reader.ReadString('\n')
		if err != nil && err != io.EOF {
			return "", err
		}
		if err == io.EOF && line == "" {
			return "", io.EOF
		}
		return line, nil
	}
	return promptSkillSelectionFunc(out, readLine, mgr, choices, statuses, defaultIdx, heading, defaultLabel)
}

func promptSkillSelectionFunc(
	out io.Writer,
	readLine func(prompt string) (string, error),
	mgr *skill.Manager,
	choices []skill.Target,
	statuses []skill.TargetStatus,
	defaultIdx []int,
	heading string,
	defaultLabel string,
) ([]skill.Target, bool, error) {
	fmt.Fprintln(out, heading)
	tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	for i, c := range choices {
		st := statuses[i]
		var tags []string
		if st.Detected {
			tags = append(tags, "detected")
		} else {
			tags = append(tags, "not detected")
		}
		tags = append(tags, string(st.State))
		fmt.Fprintf(tw, "  %d. %s\t%s\t(%s)\n", i+1, c.ID, c.SkillFile, strings.Join(tags, ", "))
	}
	_ = tw.Flush()

	defaultNums := make([]string, len(defaultIdx))
	for i, idx := range defaultIdx {
		defaultNums[i] = strconv.Itoa(idx + 1)
	}
	promptSuffix := `"all", or "q" to cancel`
	if len(defaultNums) > 0 {
		promptSuffix = fmt.Sprintf(`"all", "q" to cancel, or Enter for %s [%s]`, defaultLabel, strings.Join(defaultNums, ","))
	}

	prompt := fmt.Sprintf("Enter numbers/names (%s): ", promptSuffix)
	fmt.Fprintln(out)
	for {
		line, err := readLine(prompt)
		if err != nil {
			if err == io.EOF {
				return nil, true, nil
			}
			return nil, false, err
		}
		picked, canceled, perr := mgr.ParseSelection(line, choices, defaultIdx)
		if perr != nil {
			fmt.Fprintf(out, "  %v\n", perr)
			continue
		}
		return picked, canceled, nil
	}
}

func printSkillActionResults(out io.Writer, results []skill.ActionResult) error {
	tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	for _, r := range results {
		fmt.Fprintf(tw, "%s\t%s\t%s\n", r.Action, r.Agent, r.SkillFile)
	}
	return tw.Flush()
}

func isInteractiveInput(cmd *cobra.Command) bool {
	in := cmd.InOrStdin()
	if in == nil {
		in = os.Stdin
	}
	f, ok := in.(*os.File)
	if !ok {
		return false
	}
	return isatty.IsTerminal(f.Fd()) || isatty.IsCygwinTerminal(f.Fd())
}

func formatSkillStatusSummary(statuses []skill.TargetStatus) string {
	var parts []string
	for _, st := range statuses {
		switch st.State {
		case skill.StateInstalled:
			parts = append(parts, st.Agent)
		case skill.StateOutdated:
			parts = append(parts, st.Agent+" (outdated)")
		}
	}
	if len(parts) == 0 {
		return "none (run `isess skill install`)"
	}
	return strings.Join(parts, ", ")
}
