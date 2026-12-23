//go:build e2e

// Package e2e runs every demo scenario against the demo stack (with its
// injected bottlenecks) and asserts chokepoint names the right culprit.
//
//	make e2e            # brings the stack up, runs, tears it down
//
// Set CHOKEPOINT_E2E_KEEP=1 to leave the stack running afterwards. Reports
// for every scenario are written to e2e/out/.
package e2e

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/bograh/chokepoint/internal/analyze"
	"github.com/bograh/chokepoint/internal/config"
	"github.com/bograh/chokepoint/internal/engine"
	"github.com/bograh/chokepoint/internal/report"
)

const compose = "../demo/docker-compose.yml"

func dockerCompose(t *testing.T, args ...string) {
	t.Helper()
	cmd := exec.Command("docker", append([]string{"compose", "-f", compose}, args...)...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("docker compose %v: %v", args, err)
	}
}

func waitHealthy(t *testing.T, url string) {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		if resp, err := http.Get(url); err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(time.Second)
	}
	t.Fatalf("%s never became healthy", url)
}

func TestDemoVerdicts(t *testing.T) {
	dockerCompose(t, "up", "-d", "--build", "--wait")
	if os.Getenv("CHOKEPOINT_E2E_KEEP") == "" {
		t.Cleanup(func() { dockerCompose(t, "down", "-v") })
	}
	waitHealthy(t, "http://localhost:18080/healthz")

	outDir := "out"
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		scenario string
		want     analyze.Verdict
	}{
		{"fast", analyze.None},
		{"app", analyze.App},
		{"database", analyze.Database},
		{"lock", analyze.Database},
		{"cache", analyze.Cache},
	}
	for _, tc := range cases {
		t.Run(tc.scenario, func(t *testing.T) {
			sc, err := config.Load(filepath.Join("..", "demo", "scenarios", tc.scenario+".yaml"))
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			res, err := engine.Run(ctx, sc, engine.Options{})
			if err != nil {
				t.Fatal(err)
			}
			rep := report.New(res, "e2e")
			base := filepath.Join(outDir, tc.scenario)
			if err := rep.WriteJSON(base + ".json"); err != nil {
				t.Error(err)
			}
			if err := rep.WriteHTML(base + ".html"); err != nil {
				t.Error(err)
			}
			a := rep.Analysis
			t.Logf("verdict=%s confidence=%s scores=%v\n  %s", a.Verdict, a.Confidence, a.Scores, a.Headline)
			if a.Verdict != tc.want {
				t.Errorf("verdict = %s, want %s\nevidence: %v\nwarnings: %v", a.Verdict, tc.want, a.Evidence, a.Warnings)
			}
			if a.Confidence == analyze.Low && tc.want != analyze.None {
				t.Errorf("confidence is low for an unambiguous injected bottleneck")
			}
		})
		// Let queues drain between scenarios so one doesn't bleed into the next.
		time.Sleep(3 * time.Second)
	}
}
