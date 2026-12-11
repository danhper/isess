package cli

import (
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/danhper/isess/internal/indexer"
	"github.com/danhper/isess/internal/store"
	"github.com/spf13/cobra"
)

func newSQLCmd(flags *appFlags) *cobra.Command {
	var showSchema, asJSON, asTSV, refresh bool
	var maxRows, maxCellChars int

	cmd := &cobra.Command{
		Use:   "sql [query]",
		Short: "Run a read-only SQL query against the local SQLite database",
		Long: "Execute a single read-only SQL query against the local SQLite + FTS5 database.\n" +
			"The database is opened strictly read-only (`mode=ro` + `PRAGMA query_only = ON`).\n\n" +
			"Examples:\n" +
			"  isess sql --schema\n" +
			"  isess sql \"SELECT repo_name, COUNT(*) AS n FROM sessions GROUP BY repo_name ORDER BY n DESC\"\n" +
			"  isess sql --json \"SELECT id, title FROM sessions WHERE git_branch LIKE '%sync%'\"\n" +
			"  echo \"SELECT COUNT(*) FROM messages\" | isess sql",
		RunE: func(cmd *cobra.Command, args []string) error {
			if asJSON && asTSV {
				return fmt.Errorf("cannot combine --json and --tsv")
			}
			if maxRows < 0 {
				return fmt.Errorf("--max-rows must be >= 0")
			}
			if maxCellChars < 0 {
				return fmt.Errorf("--max-cell-chars must be >= 0")
			}

			out := cmd.OutOrStdout()
			if showSchema {
				_, err := io.WriteString(out, store.SchemaDoc())
				return err
			}

			query, err := readSQLQueryArg(cmd, args)
			if err != nil {
				return err
			}

			cfg, err := flags.loadConfig()
			if err != nil {
				return err
			}

			if refresh {
				if lk, lerr := acquireWriteLock(cfg); lerr == nil {
					if wst, oerr := store.Open(cfg.DBPath); oerr == nil {
						_, _ = indexer.Run(cmd.Context(), cfg, wst, indexer.Options{})
						wst.Close()
					}
					lk.Release()
				}
			}

			st, err := store.OpenReadOnly(cfg.DBPath)
			if err != nil {
				return err
			}
			defer st.Close()

			res, err := st.QuerySQL(cmd.Context(), query, store.SQLOptions{
				MaxRows:      maxRows,
				MaxCellChars: maxCellChars,
			})
			if err != nil {
				return err
			}

			if asJSON {
				return writeJSON(out, res)
			}
			if asTSV {
				return writeSQLTSV(out, res)
			}
			return writeSQLTable(out, res, maxRows, maxCellChars)
		},
	}

	cmd.Flags().BoolVar(&showSchema, "schema", false, "print the queryable SQLite schema and query notes")
	cmd.Flags().BoolVar(&asJSON, "json", false, "output JSON")
	cmd.Flags().BoolVar(&asTSV, "tsv", false, "output tab-separated values")
	cmd.Flags().IntVar(&maxRows, "max-rows", store.DefaultSQLMaxRows, "maximum rows to return (0 for unlimited)")
	cmd.Flags().IntVar(&maxCellChars, "max-cell-chars", store.DefaultSQLMaxCellChars, "maximum characters per cell (0 for unlimited)")
	cmd.Flags().BoolVar(&refresh, "refresh", false, "run a quick incremental index before querying")
	return cmd
}

func readSQLQueryArg(cmd *cobra.Command, args []string) (string, error) {
	readStdin := false
	if len(args) == 1 && args[0] == "-" {
		readStdin = true
	} else if len(args) > 0 {
		q := strings.TrimSpace(strings.Join(args, " "))
		if q == "" {
			return "", fmt.Errorf("empty SQL query")
		}
		return q, nil
	} else {
		in := cmd.InOrStdin()
		if f, ok := in.(*os.File); ok && isTerminalFile(f) {
			return "", fmt.Errorf("provide a SQL query argument, pipe SQL on stdin, or pass --schema")
		}
		readStdin = true
	}

	if readStdin {
		raw, err := io.ReadAll(cmd.InOrStdin())
		if err != nil {
			return "", fmt.Errorf("reading SQL from stdin: %w", err)
		}
		q := strings.TrimSpace(string(raw))
		if q == "" {
			return "", fmt.Errorf("provide a SQL query argument, pipe SQL on stdin, or pass --schema")
		}
		return q, nil
	}
	return "", fmt.Errorf("empty SQL query")
}

func formatSQLCell(v any) string {
	if v == nil {
		return "NULL"
	}
	return sanitizeFZF(fmt.Sprint(v))
}

func writeSQLTSV(out io.Writer, res *store.SQLResult) error {
	if len(res.Columns) > 0 {
		if _, err := fmt.Fprintln(out, strings.Join(res.Columns, "\t")); err != nil {
			return err
		}
	}
	for _, row := range res.Rows {
		cells := make([]string, len(row))
		for i, v := range row {
			cells[i] = formatSQLCell(v)
		}
		if _, err := fmt.Fprintln(out, strings.Join(cells, "\t")); err != nil {
			return err
		}
	}
	return nil
}

func writeSQLTable(out io.Writer, res *store.SQLResult, maxRows, maxCellChars int) error {
	if len(res.Columns) == 0 {
		_, err := fmt.Fprintln(out, "(0 rows)")
		return err
	}
	tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, strings.Join(res.Columns, "\t"))
	for _, row := range res.Rows {
		cells := make([]string, len(row))
		for i, v := range row {
			cells[i] = formatSQLCell(v)
		}
		fmt.Fprintln(tw, strings.Join(cells, "\t"))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if res.RowCount == 0 {
		fmt.Fprintln(out, "(0 rows)")
	}
	if res.Truncated {
		fmt.Fprintf(out, "(showing first %d rows; pass --max-rows 0 for all)\n", maxRows)
	}
	if res.CellsTruncated > 0 {
		fmt.Fprintf(out, "(%d cells truncated at %d chars; pass --max-cell-chars 0 for full text)\n", res.CellsTruncated, maxCellChars)
	}
	return nil
}
