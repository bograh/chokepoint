// Package report serialises a run and its analysis to JSON and renders a
// self-contained HTML report.
package report

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/bograh/chokepoint/internal/analyze"
	"github.com/bograh/chokepoint/internal/config"
	"github.com/bograh/chokepoint/internal/engine"
	"github.com/bograh/chokepoint/internal/metrics"
	"github.com/bograh/chokepoint/internal/sampler"
)

// SchemaVersion is bumped on incompatible JSON changes.
const SchemaVersion = 1

// Report is the persisted form of a run.
type Report struct {
	SchemaVersion int              `json:"schema_version"`
	ToolVersion   string           `json:"tool_version"`
	Scenario      *config.Scenario `json:"scenario"`
	Started       time.Time        `json:"started"`
	Finished      time.Time        `json:"finished"`
	Interrupted   bool             `json:"interrupted,omitempty"`
	Snapshot      metrics.Snapshot `json:"snapshot"`
	Server        []sampler.Series `json:"server,omitempty"`
	Analysis      analyze.Analysis `json:"analysis"`
}

// New builds a report from a run, analysing it.
func New(res *engine.Result, toolVersion string) *Report {
	return &Report{
		SchemaVersion: SchemaVersion,
		ToolVersion:   toolVersion,
		Scenario:      redact(res.Scenario),
		Started:       res.Started,
		Finished:      res.Finished,
		Interrupted:   res.Interrupted,
		Snapshot:      res.Snapshot,
		Server:        res.Server,
		Analysis:      analyze.Analyze(res),
	}
}

// Result reconstructs the engine result (for re-analysis).
func (r *Report) Result() *engine.Result {
	return &engine.Result{
		Scenario: r.Scenario, Snapshot: r.Snapshot, Server: r.Server,
		Started: r.Started, Finished: r.Finished, Interrupted: r.Interrupted,
	}
}

// Reanalyze recomputes the analysis with the current analyzer.
func (r *Report) Reanalyze() { r.Analysis = analyze.Analyze(r.Result()) }

// Duration is the run's wall-clock length.
func (r *Report) Duration() time.Duration { return r.Finished.Sub(r.Started) }

// WriteJSON writes the report as indented JSON.
func (r *Report) WriteJSON(path string) error {
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o644)
}

// Load reads a JSON report.
func Load(path string) (*Report, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var r Report
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("parse report %s: %w", path, err)
	}
	if r.SchemaVersion != SchemaVersion {
		return nil, fmt.Errorf("report %s has schema version %d; this chokepoint reads version %d", path, r.SchemaVersion, SchemaVersion)
	}
	return &r, nil
}

// redact returns a copy of the scenario with credentials removed, since
// reports get shared.
func redact(sc *config.Scenario) *config.Scenario {
	if sc == nil {
		return nil
	}
	c := *sc
	if sc.Targets.SQL != nil {
		t := *sc.Targets.SQL
		t.DSN = RedactDSN(t.DSN)
		c.Targets.SQL = &t
	}
	if sc.Targets.Redis != nil {
		t := *sc.Targets.Redis
		if t.Password != "" {
			t.Password = "REDACTED"
		}
		c.Targets.Redis = &t
	}
	if sc.Targets.HTTP != nil {
		t := *sc.Targets.HTTP
		t.Requests = make([]config.HTTPRequest, len(sc.Targets.HTTP.Requests))
		for i, req := range sc.Targets.HTTP.Requests {
			req.Headers = redactHeaders(req.Headers)
			t.Requests[i] = req
		}
		c.Targets.HTTP = &t
	}
	return &c
}

var sensitiveHeaders = map[string]bool{"authorization": true, "cookie": true, "x-api-key": true, "proxy-authorization": true}

func redactHeaders(h map[string]string) map[string]string {
	if len(h) == 0 {
		return h
	}
	out := make(map[string]string, len(h))
	for k, v := range h {
		if sensitiveHeaders[strings.ToLower(k)] {
			v = "REDACTED"
		}
		out[k] = v
	}
	return out
}
