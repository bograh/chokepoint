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

	"github.com/bograh/chokepoint/internal/engine"
	"github.com/bograh/chokepoint/internal/metrics"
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

func writeJSON(path string, res *engine.Result) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	if err := enc.Encode(res); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
