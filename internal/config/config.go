// Package config defines the chokepoint scenario file format and its validation.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Mode controls how chokepoint drives a layer.
type Mode string

const (
	// ModeOff disables the layer entirely.
	ModeOff Mode = "off"
	// ModeLoad drives the layer with the stage's concurrency (and optional rate).
	ModeLoad Mode = "load"
	// ModeCanary sends a low, fixed-rate probe that measures backend health
	// independently of the load being applied elsewhere.
	ModeCanary Mode = "canary"
)

// Scenario is the root of a chokepoint scenario file.
type Scenario struct {
	Name     string         `yaml:"name"`
	Warmup   Duration       `yaml:"warmup"`
	Stages   []Stage        `yaml:"stages"`
	Targets  Targets        `yaml:"targets"`
	Samplers SamplersConfig `yaml:"samplers"`
	Output   OutputConfig   `yaml:"output"`
}

// Stage is one step of the load staircase.
type Stage struct {
	Name        string   `yaml:"name"`
	Duration    Duration `yaml:"duration"`
	Concurrency int      `yaml:"concurrency"`
	// Rate caps total operations per second for each layer in load mode.
	// Zero means unlimited (closed-loop: each worker fires as fast as responses return).
	Rate float64 `yaml:"rate"`
}

// Targets groups the three layers chokepoint can exercise.
type Targets struct {
	HTTP  *HTTPTarget  `yaml:"http"`
	SQL   *SQLTarget   `yaml:"sql"`
	Redis *RedisTarget `yaml:"redis"`
}

// LayerCommon holds settings shared by every layer.
type LayerCommon struct {
	Mode Mode `yaml:"mode"`
	// CanaryRate is the probes-per-second used in canary mode.
	CanaryRate float64  `yaml:"canary_rate"`
	Timeout    Duration `yaml:"timeout"`
	// ConcurrencyScale multiplies the stage concurrency for this layer in load mode.
	ConcurrencyScale float64 `yaml:"concurrency_scale"`
}

// HTTPTarget describes HTTP load against the application.
type HTTPTarget struct {
	LayerCommon `yaml:",inline"`
	Requests    []HTTPRequest `yaml:"requests"`
}

// HTTPRequest is one weighted request template.
type HTTPRequest struct {
	Name    string            `yaml:"name"`
	Method  string            `yaml:"method"`
	URL     string            `yaml:"url"`
	Headers map[string]string `yaml:"headers"`
	Body    string            `yaml:"body"`
	Weight  int               `yaml:"weight"`
	// ExpectStatus lists acceptable status codes; empty means any 2xx/3xx.
	ExpectStatus []int `yaml:"expect_status"`
}

// SQLTarget describes load or canary probes against a SQL database.
type SQLTarget struct {
	LayerCommon `yaml:",inline"`
	Driver      string     `yaml:"driver"`
	DSN         string     `yaml:"dsn"`
	MaxConns    int        `yaml:"max_conns"`
	Queries     []SQLQuery `yaml:"queries"`
}

// SQLQuery is one weighted query.
type SQLQuery struct {
	Name   string `yaml:"name"`
	Query  string `yaml:"query"`
	Args   []any  `yaml:"args"`
	Weight int    `yaml:"weight"`
}

// RedisTarget describes load or canary probes against Redis.
type RedisTarget struct {
	LayerCommon `yaml:",inline"`
	Addr        string         `yaml:"addr"`
	Username    string         `yaml:"username"`
	Password    string         `yaml:"password"`
	DB          int            `yaml:"db"`
	PoolSize    int            `yaml:"pool_size"`
	Commands    []RedisCommand `yaml:"commands"`
}

// RedisCommand is one weighted command, e.g. args: [GET, "user:{{rand 1 1000}}"].
type RedisCommand struct {
	Name   string   `yaml:"name"`
	Args   []string `yaml:"args"`
	Weight int      `yaml:"weight"`
}

// SamplersConfig toggles server-side metric sampling.
type SamplersConfig struct {
	Interval Duration `yaml:"interval"`
	Postgres bool     `yaml:"postgres"`
	Redis    bool     `yaml:"redis"`
}

// OutputConfig controls report files.
type OutputConfig struct {
	JSON string `yaml:"json"`
	HTML string `yaml:"html"`
}

// Supported SQL drivers.
var supportedDrivers = map[string]bool{"postgres": true, "mysql": true}

// Load reads, env-expands, parses, defaults and validates a scenario file.
func Load(path string) (*Scenario, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read scenario: %w", err)
	}
	return Parse(raw)
}

var envRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(?::-([^}]*))?\}`)

// ExpandEnv replaces ${VAR} and ${VAR:-default} with environment values.
// Bare $VAR is deliberately left alone so SQL placeholders like $1 survive.
func ExpandEnv(s string) string {
	return envRef.ReplaceAllStringFunc(s, func(m string) string {
		sub := envRef.FindStringSubmatch(m)
		if v, ok := os.LookupEnv(sub[1]); ok && v != "" {
			return v
		}
		return sub[2]
	})
}

// Parse parses scenario YAML after expanding ${VAR} references from the environment.
func Parse(raw []byte) (*Scenario, error) {
	dec := yaml.NewDecoder(bytes.NewReader([]byte(ExpandEnv(string(raw)))))
	dec.KnownFields(true)
	var s Scenario
	if err := dec.Decode(&s); err != nil {
		return nil, fmt.Errorf("parse scenario: %w", err)
	}
	s.ApplyDefaults()
	if err := s.Validate(); err != nil {
		return nil, err
	}
	return &s, nil
}

// ApplyDefaults fills zero values with sensible defaults.
func (s *Scenario) ApplyDefaults() {
	if s.Name == "" {
		s.Name = "chokepoint"
	}
	if s.Samplers.Interval == 0 {
		s.Samplers.Interval = Duration(time.Second)
	}
	for i := range s.Stages {
		if s.Stages[i].Name == "" {
			s.Stages[i].Name = fmt.Sprintf("stage-%d", i+1)
		}
	}
	defaultCommon := func(c *LayerCommon) {
		if c.Mode == "" {
			c.Mode = ModeLoad
		}
		if c.CanaryRate == 0 {
			c.CanaryRate = 5
		}
		if c.Timeout == 0 {
			c.Timeout = Duration(10 * time.Second)
		}
		if c.ConcurrencyScale == 0 {
			c.ConcurrencyScale = 1
		}
	}
	if t := s.Targets.HTTP; t != nil {
		defaultCommon(&t.LayerCommon)
		for i := range t.Requests {
			r := &t.Requests[i]
			if r.Method == "" {
				r.Method = "GET"
			}
			r.Method = strings.ToUpper(r.Method)
			if r.Weight == 0 {
				r.Weight = 1
			}
			if r.Name == "" {
				r.Name = r.Method + " " + r.URL
			}
		}
	}
	if t := s.Targets.SQL; t != nil {
		defaultCommon(&t.LayerCommon)
		if t.Driver == "" {
			t.Driver = "postgres"
		}
		if t.MaxConns == 0 {
			t.MaxConns = 50
		}
		for i := range t.Queries {
			if t.Queries[i].Weight == 0 {
				t.Queries[i].Weight = 1
			}
			if t.Queries[i].Name == "" {
				t.Queries[i].Name = fmt.Sprintf("query-%d", i+1)
			}
		}
	}
	if t := s.Targets.Redis; t != nil {
		defaultCommon(&t.LayerCommon)
		if t.Addr == "" {
			t.Addr = "localhost:6379"
		}
		if t.PoolSize == 0 {
			t.PoolSize = 50
		}
		for i := range t.Commands {
			c := &t.Commands[i]
			if c.Weight == 0 {
				c.Weight = 1
			}
			if c.Name == "" && len(c.Args) > 0 {
				c.Name = strings.ToUpper(c.Args[0])
			}
		}
	}
}

// Validate reports every problem in the scenario at once.
func (s *Scenario) Validate() error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }

	if len(s.Stages) == 0 {
		add("stages: at least one stage is required")
	}
	for i, st := range s.Stages {
		if st.Duration <= 0 {
			add("stages[%d]: duration must be > 0", i)
		}
		if st.Concurrency <= 0 {
			add("stages[%d]: concurrency must be > 0", i)
		}
		if st.Rate < 0 {
			add("stages[%d]: rate must be >= 0", i)
		}
	}
	if s.Warmup < 0 {
		add("warmup: must be >= 0")
	}

	validCommon := func(layer string, c LayerCommon) {
		switch c.Mode {
		case ModeOff, ModeLoad, ModeCanary:
		default:
			add("targets.%s.mode: must be one of off, load, canary (got %q)", layer, c.Mode)
		}
		if c.CanaryRate < 0 {
			add("targets.%s.canary_rate: must be >= 0", layer)
		}
		if c.Timeout < 0 {
			add("targets.%s.timeout: must be >= 0", layer)
		}
		if c.ConcurrencyScale < 0 {
			add("targets.%s.concurrency_scale: must be >= 0", layer)
		}
	}

	active := 0
	if t := s.Targets.HTTP; t != nil {
		validCommon("http", t.LayerCommon)
		if t.Mode != ModeOff {
			active++
			if len(t.Requests) == 0 {
				add("targets.http.requests: at least one request is required")
			}
		}
		for i, r := range t.Requests {
			u, err := url.Parse(r.URL)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				add("targets.http.requests[%d].url: must be an absolute http(s) URL (got %q)", i, r.URL)
			}
			if r.Weight < 0 {
				add("targets.http.requests[%d].weight: must be >= 0", i)
			}
		}
	}
	if t := s.Targets.SQL; t != nil {
		validCommon("sql", t.LayerCommon)
		if t.Mode != ModeOff {
			active++
			if !supportedDrivers[t.Driver] {
				add("targets.sql.driver: must be postgres or mysql (got %q)", t.Driver)
			}
			if t.DSN == "" {
				add("targets.sql.dsn: is required")
			}
			if len(t.Queries) == 0 {
				add("targets.sql.queries: at least one query is required")
			}
		}
		for i, q := range t.Queries {
			if strings.TrimSpace(q.Query) == "" {
				add("targets.sql.queries[%d].query: is required", i)
			}
			if q.Weight < 0 {
				add("targets.sql.queries[%d].weight: must be >= 0", i)
			}
		}
	}
	if t := s.Targets.Redis; t != nil {
		validCommon("redis", t.LayerCommon)
		if t.Mode != ModeOff {
			active++
			if len(t.Commands) == 0 {
				add("targets.redis.commands: at least one command is required")
			}
		}
		for i, c := range t.Commands {
			if len(c.Args) == 0 {
				add("targets.redis.commands[%d].args: is required", i)
			}
			if c.Weight < 0 {
				add("targets.redis.commands[%d].weight: must be >= 0", i)
			}
		}
	}
	if active == 0 {
		add("targets: at least one of http, sql, redis must be enabled")
	}
	if s.Samplers.Postgres && (s.Targets.SQL == nil || s.Targets.SQL.Driver != "postgres") {
		add("samplers.postgres: requires a postgres sql target")
	}
	if s.Samplers.Redis && s.Targets.Redis == nil {
		add("samplers.redis: requires a redis target")
	}
	return errors.Join(errs...)
}

// TotalDuration is warmup plus all stage durations.
func (s *Scenario) TotalDuration() time.Duration {
	total := s.Warmup.D()
	for _, st := range s.Stages {
		total += st.Duration.D()
	}
	return total
}

// Duration is a time.Duration that unmarshals from strings like "30s" or "1m30s".
type Duration time.Duration

// D returns the value as a time.Duration.
func (d Duration) D() time.Duration { return time.Duration(d) }

// String formats the duration.
func (d Duration) String() string { return time.Duration(d).String() }

// UnmarshalYAML accepts Go duration strings, or integers meaning seconds.
func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	var s string
	if err := n.Decode(&s); err != nil {
		return err
	}
	if parsed, err := time.ParseDuration(s); err == nil {
		*d = Duration(parsed)
		return nil
	}
	var secs int64
	if err := n.Decode(&secs); err == nil {
		*d = Duration(time.Duration(secs) * time.Second)
		return nil
	}
	return fmt.Errorf("line %d: invalid duration %q (use e.g. 30s, 2m)", n.Line, s)
}

// MarshalYAML renders the duration as a string.
func (d Duration) MarshalYAML() (any, error) { return d.String(), nil }

// MarshalText renders the duration as a string (used by JSON reports).
func (d Duration) MarshalText() ([]byte, error) { return []byte(d.String()), nil }

// UnmarshalText parses a duration string.
func (d *Duration) UnmarshalText(b []byte) error {
	p, err := time.ParseDuration(string(b))
	if err != nil {
		return err
	}
	*d = Duration(p)
	return nil
}
