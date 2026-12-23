package report

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bograh/chokepoint/internal/config"
	"github.com/bograh/chokepoint/internal/engine"
	"github.com/bograh/chokepoint/internal/metrics"
	"github.com/bograh/chokepoint/internal/sampler"
)

func TestRedactDSN(t *testing.T) {
	cases := map[string]string{
		"postgres://app:s3cret@db:5432/shop?sslmode=disable": "postgres://app:REDACTED@db:5432/shop?sslmode=disable",
		"postgres://app@db/shop":                             "postgres://app@db/shop",
		"postgres://db/shop?password=s3cret&user=app":        "postgres://db/shop?password=REDACTED&user=app",
		"host=db user=app password=s3cret dbname=shop":       "host=db user=app password=REDACTED dbname=shop",
		"host=db password='a b' dbname=shop":                 "host=db password=REDACTED dbname=shop",
		"app:s3cret@tcp(db:3306)/shop":                       "app:REDACTED@tcp(db:3306)/shop",
		"app@tcp(db:3306)/shop":                              "app@tcp(db:3306)/shop",
	}
	for in, want := range cases {
		if got := RedactDSN(in); got != want {
			t.Errorf("RedactDSN(%q) = %q, want %q", in, got, want)
		}
	}
}

// fixture builds a small but complete result: HTTP degrades, DB canary flat.
func fixture(name string) *engine.Result {
	sc := &config.Scenario{
		Name:   name,
		Stages: []config.Stage{{Name: "low", Concurrency: 5, Duration: config.Duration(2 * time.Second)}, {Name: "high", Concurrency: 50, Duration: config.Duration(2 * time.Second)}},
		Targets: config.Targets{
			HTTP: &config.HTTPTarget{Requests: []config.HTTPRequest{{URL: "http://app/", Headers: map[string]string{"Authorization": "Bearer xyz", "Accept": "json"}}}},
			SQL:  &config.SQLTarget{LayerCommon: config.LayerCommon{Mode: config.ModeCanary}, DSN: "postgres://u:pw@db/x", Queries: []config.SQLQuery{{Query: "SELECT 1"}}},
		},
		Samplers: config.SamplersConfig{Postgres: true},
	}
	sc.ApplyDefaults()
	t0 := time.Unix(1_700_000_000, 0)
	rec := metrics.NewRecorder(t0, time.Second)
	rec.BeginStage("low", false, t0)
	rec.BeginStage("high", false, t0.Add(2*time.Second))
	rec.End(t0.Add(4 * time.Second))
	for i := 0; i < 400; i++ {
		at := t0.Add(time.Duration(i) * 10 * time.Millisecond)
		lat := 10 * time.Millisecond
		if i >= 200 {
			lat = 90 * time.Millisecond
		}
		rec.Record(metrics.Key{Layer: metrics.HTTP, Kind: metrics.Load}, "GET /", at, lat, "")
		if i%10 == 0 {
			rec.Record(metrics.Key{Layer: metrics.SQL, Kind: metrics.Canary}, "SELECT 1", at, time.Millisecond, "")
		}
	}
	return &engine.Result{
		Scenario: sc, Snapshot: rec.Snapshot(t0.Add(4 * time.Second)),
		Server:  []sampler.Series{{Name: "postgres", Points: []sampler.Point{{T: 0.5, V: map[string]float64{"active": 1}}, {T: 2.5, V: map[string]float64{"active": 2}}}}},
		Started: t0, Finished: t0.Add(4 * time.Second),
	}
}

func TestNewRedactsAndAnalyses(t *testing.T) {
	res := fixture("shop")
	rep := New(res, "v1.2.3")
	if rep.Scenario.Targets.SQL.DSN != "postgres://u:REDACTED@db/x" {
		t.Errorf("dsn = %q", rep.Scenario.Targets.SQL.DSN)
	}
	if res.Scenario.Targets.SQL.DSN != "postgres://u:pw@db/x" {
		t.Error("redaction must not mutate the caller's scenario")
	}
	h := rep.Scenario.Targets.HTTP.Requests[0].Headers
	if h["Authorization"] != "REDACTED" || h["Accept"] != "json" {
		t.Errorf("headers = %v", h)
	}
	if res.Scenario.Targets.HTTP.Requests[0].Headers["Authorization"] != "Bearer xyz" {
		t.Error("header redaction must not mutate the caller's scenario")
	}
	if rep.Analysis.Verdict != "app" {
		t.Errorf("verdict = %s (%s)", rep.Analysis.Verdict, rep.Analysis.Headline)
	}
}

func TestJSONRoundTripAndReanalyze(t *testing.T) {
	rep := New(fixture("shop"), "dev")
	path := filepath.Join(t.TempDir(), "r.json")
	if err := rep.WriteJSON(path); err != nil {
		t.Fatal(err)
	}
	back, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if back.Scenario.Stages[1].Duration.D() != 2*time.Second || len(back.Snapshot.Series) != 2 || len(back.Server) != 1 {
		t.Fatalf("round trip lost data: %+v", back.Scenario.Stages)
	}
	verdict, headline := back.Analysis.Verdict, back.Analysis.Headline
	back.Analysis.Verdict = "tampered"
	back.Reanalyze()
	if back.Analysis.Verdict != verdict || back.Analysis.Headline != headline {
		t.Errorf("re-analysis differs: %s / %s vs %s / %s", back.Analysis.Verdict, back.Analysis.Headline, verdict, headline)
	}
}

func TestLoadRejectsOtherSchema(t *testing.T) {
	rep := New(fixture("x"), "dev")
	rep.SchemaVersion = 99
	path := filepath.Join(t.TempDir(), "r.json")
	if err := rep.WriteJSON(path); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "schema version 99") {
		t.Errorf("err = %v", err)
	}
}

func TestHTMLIsSelfContainedAndEscaped(t *testing.T) {
	evil := `shop</script><script>alert(1)</script>`
	rep := New(fixture(evil), "dev")
	var buf bytes.Buffer
	if err := rep.RenderHTML(&buf); err != nil {
		t.Fatal(err)
	}
	html := buf.String()
	if strings.Count(html, "<script") != 2 || strings.Count(html, "</script>") != 2 {
		t.Errorf("script tags were injected: %d open, %d close", strings.Count(html, "<script"), strings.Count(html, "</script>"))
	}
	for _, want := range []string{"Latency relative to baseline", "app", "report-data", "high confidence"} {
		if !strings.Contains(html, want) {
			t.Errorf("html missing %q", want)
		}
	}
	for _, bad := range []string{"http://cdn", "https://cdn", "<link rel=\"stylesheet\""} {
		if strings.Contains(html, bad) {
			t.Errorf("html should be self-contained, found %q", bad)
		}
	}
	if strings.Contains(html, "pw@db") {
		t.Error("password leaked into HTML")
	}
}
