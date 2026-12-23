package config

import (
	"strings"
	"testing"
	"time"
)

const validYAML = `
name: checkout
warmup: 5s
stages:
  - duration: 30s
    concurrency: 10
  - name: heavy
    duration: 1m
    concurrency: 50
    rate: 200
targets:
  http:
    requests:
      - url: http://localhost:8080/checkout
        method: post
        body: '{"sku": 1}'
  sql:
    mode: canary
    dsn: ${CP_TEST_DSN:-postgres://localhost/db}
    queries:
      - query: SELECT * FROM orders WHERE id = $1
        args: [1]
  redis:
    mode: canary
    commands:
      - args: [GET, "user:1"]
samplers:
  postgres: true
  redis: true
`

func TestParseValidAppliesDefaults(t *testing.T) {
	s, err := Parse([]byte(validYAML))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if s.Name != "checkout" || s.Warmup.D() != 5*time.Second {
		t.Errorf("name/warmup = %q/%v", s.Name, s.Warmup)
	}
	if got := s.Stages[0].Name; got != "stage-1" {
		t.Errorf("default stage name = %q", got)
	}
	if got := s.Stages[1].Duration.D(); got != time.Minute {
		t.Errorf("stage duration = %v", got)
	}
	h := s.Targets.HTTP
	if h.Mode != ModeLoad || h.Requests[0].Method != "POST" || h.Requests[0].Weight != 1 {
		t.Errorf("http defaults not applied: %+v", h)
	}
	if h.Timeout.D() != 10*time.Second || h.CanaryRate != 5 || h.ConcurrencyScale != 1 {
		t.Errorf("common defaults not applied: %+v", h.LayerCommon)
	}
	q := s.Targets.SQL
	if q.Driver != "postgres" || q.Mode != ModeCanary || q.MaxConns != 50 {
		t.Errorf("sql defaults: %+v", q)
	}
	if q.DSN != "postgres://localhost/db" {
		t.Errorf("env default not used: %q", q.DSN)
	}
	if !strings.Contains(q.Queries[0].Query, "$1") {
		t.Errorf("SQL placeholder mangled: %q", q.Queries[0].Query)
	}
	r := s.Targets.Redis
	if r.Addr != "localhost:6379" || r.Commands[0].Name != "GET" {
		t.Errorf("redis defaults: %+v", r)
	}
	if s.Samplers.Interval.D() != time.Second {
		t.Errorf("sampler interval = %v", s.Samplers.Interval)
	}
	if got, want := s.TotalDuration(), 5*time.Second+30*time.Second+time.Minute; got != want {
		t.Errorf("TotalDuration = %v, want %v", got, want)
	}
}

func TestParseExpandsEnv(t *testing.T) {
	t.Setenv("CP_TEST_DSN", "postgres://override/db")
	s, err := Parse([]byte(validYAML))
	if err != nil {
		t.Fatal(err)
	}
	if s.Targets.SQL.DSN != "postgres://override/db" {
		t.Errorf("DSN = %q", s.Targets.SQL.DSN)
	}
}

func TestDurationAcceptsIntegerSeconds(t *testing.T) {
	s, err := Parse([]byte(`
stages: [{duration: 15, concurrency: 1}]
targets: {redis: {commands: [{args: [PING]}]}}
`))
	if err != nil {
		t.Fatal(err)
	}
	if s.Stages[0].Duration.D() != 15*time.Second {
		t.Errorf("duration = %v", s.Stages[0].Duration)
	}
}

func TestParseErrors(t *testing.T) {
	cases := map[string]struct {
		yaml string
		want []string
	}{
		"no stages or targets": {
			yaml: `name: x`,
			want: []string{"at least one stage", "at least one of http, sql, redis"},
		},
		"bad stage values": {
			yaml: `
stages: [{duration: 0s, concurrency: 0, rate: -1}]
targets: {redis: {commands: [{args: [PING]}]}}`,
			want: []string{"duration must be > 0", "concurrency must be > 0", "rate must be >= 0"},
		},
		"bad http": {
			yaml: `
stages: [{duration: 1s, concurrency: 1}]
targets: {http: {mode: blast, requests: [{url: "localhost:8080"}]}}`,
			want: []string{"mode: must be one of", "absolute http(s) URL"},
		},
		"bad sql": {
			yaml: `
stages: [{duration: 1s, concurrency: 1}]
targets: {sql: {driver: oracle, queries: [{query: " "}]}}`,
			want: []string{"driver: must be postgres or mysql", "dsn: is required", "query: is required"},
		},
		"sampler without target": {
			yaml: `
stages: [{duration: 1s, concurrency: 1}]
targets: {redis: {commands: [{args: [PING]}]}}
samplers: {postgres: true}`,
			want: []string{"samplers.postgres"},
		},
		"unknown field": {
			yaml: `
stages: [{duration: 1s, concurrency: 1, concurency: 2}]`,
			want: []string{"concurency"},
		},
		"bad duration": {
			yaml: `stages: [{duration: soon, concurrency: 1}]`,
			want: []string{"invalid duration"},
		},
		"off layer does not count": {
			yaml: `
stages: [{duration: 1s, concurrency: 1}]
targets: {redis: {mode: "off"}}`,
			want: []string{"at least one of http, sql, redis"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(tc.yaml))
			if err == nil {
				t.Fatal("expected error")
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q does not mention %q", err, w)
				}
			}
		})
	}
}

func TestExpandEnv(t *testing.T) {
	t.Setenv("CP_A", "alpha")
	cases := map[string]string{
		"${CP_A}":            "alpha",
		"${CP_MISSING}":      "",
		"${CP_MISSING:-def}": "def",
		"${CP_A:-def}":       "alpha",
		"$CP_A $1 $$":        "$CP_A $1 $$",
	}
	for in, want := range cases {
		if got := ExpandEnv(in); got != want {
			t.Errorf("ExpandEnv(%q) = %q, want %q", in, got, want)
		}
	}
}
