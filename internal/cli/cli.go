// Package cli wires chokepoint's commands together.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/bograh/chokepoint/examples"
	"github.com/bograh/chokepoint/internal/config"
	"github.com/bograh/chokepoint/internal/engine"
	"github.com/bograh/chokepoint/internal/report"
)

// Version is set at build time via -ldflags "-X github.com/bograh/chokepoint/internal/cli.Version=...".
var Version = "dev"

// Execute runs the CLI and returns the process exit code.
func Execute(args []string, stdout, stderr io.Writer) int {
	root := NewRootCmd(stdout, stderr)
	root.SetArgs(args)
	if err := root.Execute(); err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	return 0
}

// NewRootCmd builds the command tree.
func NewRootCmd(stdout, stderr io.Writer) *cobra.Command {
	root := &cobra.Command{
		Use:   "chokepoint",
		Short: "Find out whether the bottleneck is your app, your database, or your cache",
		Long: `chokepoint drives concurrent HTTP, database and Redis load in a staircase of
stages, records latency for every layer, correlates them, and tells you which
layer saturates first: the app, the database, or the cache.`,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.SetOut(stdout)
	root.SetErr(stderr)
	root.AddCommand(newValidateCmd(), newRunCmd(), newReportCmd(), newInitCmd(), newVersionCmd())
	return root
}

func newValidateCmd() *cobra.Command {
	var file string
	cmd := &cobra.Command{
		Use:   "validate",
		Short: "Check a scenario file and print the load plan",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := config.Load(file)
			if err != nil {
				return err
			}
			printPlan(cmd.OutOrStdout(), s)
			fmt.Fprintln(cmd.OutOrStdout(), "\nscenario is valid")
			return nil
		},
	}
	cmd.Flags().StringVarP(&file, "file", "f", "chokepoint.yaml", "scenario file")
	return cmd
}

func newRunCmd() *cobra.Command {
	var (
		file     string
		jsonOut  string
		htmlOut  string
		quiet    bool
		duration time.Duration
	)
	cmd := &cobra.Command{
		Use:   "run",
		Short: "Run a scenario and report the bottleneck",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := config.Load(file)
			if err != nil {
				return err
			}
			if jsonOut != "" {
				s.Output.JSON = jsonOut
			}
			if htmlOut != "" {
				s.Output.HTML = htmlOut
			}
			out, errOut := cmd.OutOrStdout(), cmd.ErrOrStderr()
			printPlan(out, s)
			fmt.Fprintln(out)

			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			if duration > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, duration)
				defer cancel()
			}
			opts := engine.Options{}
			if !quiet {
				opts.OnProgress = func(p engine.Progress) { fmt.Fprintln(errOut, progressLine(p)) }
			}
			res, err := engine.Run(ctx, s, opts)
			if err != nil {
				return err
			}
			if res.Interrupted {
				fmt.Fprintln(errOut, "run interrupted — reporting partial results")
			}
			printSummary(out, res)
			rep := report.New(res, Version)
			printVerdict(out, rep.Analysis)
			return writeReports(out, rep, s.Output.JSON, s.Output.HTML)
		},
	}
	cmd.Flags().StringVarP(&file, "file", "f", "chokepoint.yaml", "scenario file")
	cmd.Flags().StringVar(&jsonOut, "json", "", "write the JSON report here (overrides output.json)")
	cmd.Flags().StringVar(&htmlOut, "html", "", "write the HTML report here (overrides output.html)")
	cmd.Flags().BoolVarP(&quiet, "quiet", "q", false, "no live progress")
	cmd.Flags().DurationVar(&duration, "max-duration", 0, "stop the run after this long")
	return cmd
}

func newReportCmd() *cobra.Command {
	var htmlOut, jsonOut string
	var keep bool
	cmd := &cobra.Command{
		Use:   "report <report.json>",
		Short: "Re-render (and re-analyse) a saved JSON report",
		Long: `Loads a JSON report written by "chokepoint run", re-runs the analysis with this
version of chokepoint (unless --keep-analysis), prints the verdict, and optionally
writes HTML and/or updated JSON.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			rep, err := report.Load(args[0])
			if err != nil {
				return err
			}
			if !keep {
				rep.Reanalyze()
			}
			out := cmd.OutOrStdout()
			printVerdict(out, rep.Analysis)
			return writeReports(out, rep, jsonOut, htmlOut)
		},
	}
	cmd.Flags().StringVar(&htmlOut, "html", "", "write an HTML report")
	cmd.Flags().StringVar(&jsonOut, "json", "", "write the (re-analysed) JSON report")
	cmd.Flags().BoolVar(&keep, "keep-analysis", false, "use the analysis stored in the report instead of recomputing it")
	return cmd
}

func writeReports(out io.Writer, rep *report.Report, jsonPath, htmlPath string) error {
	if jsonPath != "" {
		if err := rep.WriteJSON(jsonPath); err != nil {
			return err
		}
		fmt.Fprintf(out, "\nwrote %s\n", jsonPath)
	}
	if htmlPath != "" {
		if err := rep.WriteHTML(htmlPath); err != nil {
			return err
		}
		fmt.Fprintf(out, "wrote %s\n", htmlPath)
	}
	return nil
}

func newInitCmd() *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:   "init [path]",
		Short: "Write a starter scenario file",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			path := "chokepoint.yaml"
			if len(args) == 1 {
				path = args[0]
			}
			flags := os.O_WRONLY | os.O_CREATE | os.O_EXCL
			if force {
				flags = os.O_WRONLY | os.O_CREATE | os.O_TRUNC
			}
			f, err := os.OpenFile(path, flags, 0o644)
			if errors.Is(err, os.ErrExist) {
				return fmt.Errorf("%s already exists (use --force to overwrite)", path)
			}
			if err != nil {
				return err
			}
			if _, err := f.Write(examples.Scenario); err != nil {
				f.Close()
				return err
			}
			if err := f.Close(); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "wrote %s\n", path)
			return nil
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "overwrite an existing file")
	return cmd
}

func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the chokepoint version",
		Args:  cobra.NoArgs,
		Run: func(cmd *cobra.Command, _ []string) {
			fmt.Fprintln(cmd.OutOrStdout(), "chokepoint", Version)
		},
	}
}

func printPlan(w io.Writer, s *config.Scenario) {
	fmt.Fprintf(w, "scenario %q — total %s (warmup %s)\n\n", s.Name, s.TotalDuration(), s.Warmup)

	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "STAGE\tDURATION\tCONCURRENCY\tRATE")
	for _, st := range s.Stages {
		rate := "unlimited"
		if st.Rate > 0 {
			rate = fmt.Sprintf("%g/s", st.Rate)
		}
		fmt.Fprintf(tw, "%s\t%s\t%d\t%s\n", st.Name, st.Duration, st.Concurrency, rate)
	}
	tw.Flush()
	fmt.Fprintln(w)

	tw = tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "LAYER\tMODE\tOPERATIONS")
	if t := s.Targets.HTTP; t != nil {
		fmt.Fprintf(tw, "http\t%s\t%s\n", describeMode(t.LayerCommon), joinNames(len(t.Requests), func(i int) string { return t.Requests[i].Name }))
	}
	if t := s.Targets.SQL; t != nil {
		fmt.Fprintf(tw, "sql (%s)\t%s\t%s\n", t.Driver, describeMode(t.LayerCommon), joinNames(len(t.Queries), func(i int) string { return t.Queries[i].Name }))
	}
	if t := s.Targets.Redis; t != nil {
		fmt.Fprintf(tw, "redis\t%s\t%s\n", describeMode(t.LayerCommon), joinNames(len(t.Commands), func(i int) string { return t.Commands[i].Name }))
	}
	tw.Flush()
}

func describeMode(c config.LayerCommon) string {
	switch c.Mode {
	case config.ModeCanary:
		return fmt.Sprintf("canary @ %g/s", c.CanaryRate)
	case config.ModeLoad:
		if c.ConcurrencyScale != 1 {
			return fmt.Sprintf("load ×%g", c.ConcurrencyScale)
		}
		return "load"
	default:
		return string(c.Mode)
	}
}

func joinNames(n int, name func(int) string) string {
	names := make([]string, n)
	for i := range names {
		names[i] = name(i)
	}
	return strings.Join(names, ", ")
}
