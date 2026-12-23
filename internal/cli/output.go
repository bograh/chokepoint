package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/bograh/chokepoint/internal/analyze"
	"github.com/bograh/chokepoint/internal/engine"
	"github.com/bograh/chokepoint/internal/metrics"
	"github.com/bograh/chokepoint/internal/sampler"
)

// progressLine renders one compact live status line from the latest complete window.
func progressLine(p engine.Progress) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[%s/%s] %-10s c=%-4d", fmtClock(p.Elapsed), fmtClock(p.Total), p.Stage, p.Concurrency)
	for _, s := range p.Snapshot.Series {
		w := lastFullWindow(s.Windows)
		fmt.Fprintf(&b, " | %s %6.0f/s p95 %7.2fms", s.Key, w.Throughput, w.P95)
		if w.Errors > 0 {
			fmt.Fprintf(&b, " err %.1f%%", 100*w.ErrorRate())
		}
	}
	return b.String()
}

// lastFullWindow skips the still-filling final window.
func lastFullWindow(ws []metrics.Stats) metrics.Stats {
	switch n := len(ws); {
	case n >= 2:
		return ws[n-2]
	case n == 1:
		return ws[0]
	}
	return metrics.Stats{}
}

func fmtClock(d time.Duration) string {
	d = d.Round(time.Second)
	return fmt.Sprintf("%02d:%02d", int(d.Minutes()), int(d.Seconds())%60)
}

// printSummary prints a per-series, per-stage table.
func printSummary(w io.Writer, res *engine.Result) {
	snap := res.Snapshot
	fmt.Fprintf(w, "results (%s)\n\n", res.Finished.Sub(res.Started).Round(time.Millisecond))
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', tabwriter.AlignRight)
	fmt.Fprintln(tw, "SERIES\tSTAGE\tOPS/S\tP50 MS\tP95 MS\tP99 MS\tERRORS\t")
	for _, s := range snap.Series {
		for i, st := range snap.Stages {
			if st.Warmup {
				continue
			}
			ss := s.Stages[i]
			fmt.Fprintf(tw, "%s\t%s\t%.1f\t%.2f\t%.2f\t%.2f\t%s\t\n",
				s.Key, st.Name, ss.Throughput, ss.P50, ss.P95, ss.P99, fmtErrors(ss))
		}
	}
	tw.Flush()
	printServer(w, res)
}

// printServer shows per-stage means (and peaks) of the key server-side gauges.
func printServer(w io.Writer, res *engine.Result) {
	for _, srv := range res.Server {
		keys := sampler.KeyMetrics[srv.Name]
		if len(keys) == 0 {
			continue
		}
		fmt.Fprintf(w, "\nserver: %s (mean / peak per stage)\n", srv.Name)
		if len(srv.Points) == 0 {
			fmt.Fprintf(w, "  no samples (%d errors; last: %s)\n", srv.Errors, srv.LastError)
			continue
		}
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', tabwriter.AlignRight)
		fmt.Fprint(tw, "STAGE\t")
		for _, k := range keys {
			fmt.Fprintf(tw, "%s\t", strings.ToUpper(k))
		}
		fmt.Fprintln(tw)
		for _, st := range res.Snapshot.Stages {
			if st.Warmup {
				continue
			}
			fmt.Fprintf(tw, "%s\t", st.Name)
			for _, k := range keys {
				a := srv.Aggregate(k, st.Start, st.End)
				if a.N == 0 {
					fmt.Fprint(tw, "-\t")
					continue
				}
				fmt.Fprintf(tw, "%s / %s\t", fmtNum(a.Mean), fmtNum(a.Max))
			}
			fmt.Fprintln(tw)
		}
		tw.Flush()
		if srv.Errors > 0 {
			fmt.Fprintf(w, "  (%d sampling errors; last: %s)\n", srv.Errors, srv.LastError)
		}
	}
}

func fmtNum(v float64) string {
	switch {
	case v >= 100:
		return fmt.Sprintf("%.0f", v)
	case v >= 10:
		return fmt.Sprintf("%.1f", v)
	default:
		return fmt.Sprintf("%.2f", v)
	}
}

func fmtErrors(s metrics.Stats) string {
	if s.Errors == 0 {
		return "0"
	}
	kinds := make([]string, 0, len(s.ErrorKinds))
	for k, v := range s.ErrorKinds {
		kinds = append(kinds, fmt.Sprintf("%s:%d", k, v))
	}
	sort.Strings(kinds)
	return fmt.Sprintf("%.1f%% (%s)", 100*s.ErrorRate(), strings.Join(kinds, " "))
}

// report is the JSON document written after a run.
type report struct {
	*engine.Result
	Analysis analyze.Analysis `json:"analysis"`
}

// printVerdict prints the analysis.
func printVerdict(w io.Writer, a analyze.Analysis) {
	bar := strings.Repeat("─", 72)
	fmt.Fprintf(w, "\n%s\nVERDICT: %s (%s confidence)\n%s\n%s\n", bar, strings.ToUpper(string(a.Verdict)), a.Confidence, bar, a.Headline)
	list := func(title string, items []string) {
		if len(items) == 0 {
			return
		}
		fmt.Fprintf(w, "\n%s\n", title)
		for _, it := range items {
			fmt.Fprintf(w, "  • %s\n", it)
		}
	}
	list("Evidence", a.Evidence)
	list("Next steps", a.Recommendations)
	list("Warnings", a.Warnings)
	if len(a.Scores) > 0 {
		keys := make([]string, 0, len(a.Scores))
		for k := range a.Scores {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, len(keys))
		for i, k := range keys {
			parts[i] = fmt.Sprintf("%s %.2f", k, a.Scores[k])
		}
		fmt.Fprintf(w, "\nScores: %s\n", strings.Join(parts, " · "))
	}
}

func writeJSON(path string, res *engine.Result, a analyze.Analysis) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	if err := enc.Encode(report{Result: res, Analysis: a}); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
