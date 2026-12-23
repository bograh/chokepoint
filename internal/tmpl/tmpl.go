// Package tmpl renders operation templates such as "user:{{rand 1 10000}}" so
// load spreads across keys, rows and URLs instead of hammering one hot value.
//
// Functions:
//
//	{{rand MIN MAX}}   random int in [MIN, MAX]
//	{{seq}}            process-wide increasing counter starting at 1
//	{{uuid}}           random UUIDv4
//	{{randstr N}}      N random alphanumeric characters
//	{{pick "a" "b"}}   one of the arguments at random
//	{{now}}            current Unix time in milliseconds
package tmpl

import (
	"crypto/rand"
	"fmt"
	mrand "math/rand/v2"
	"strings"
	"sync/atomic"
	"text/template"
	"time"
)

var seq atomic.Int64

var funcs = template.FuncMap{
	"rand": func(lo, hi int) (int, error) {
		if hi < lo {
			return 0, fmt.Errorf("rand: max %d < min %d", hi, lo)
		}
		return lo + mrand.IntN(hi-lo+1), nil
	},
	"seq":  func() int64 { return seq.Add(1) },
	"uuid": uuid,
	"randstr": func(n int) string {
		const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
		b := make([]byte, n)
		for i := range b {
			b[i] = alphabet[mrand.IntN(len(alphabet))]
		}
		return string(b)
	},
	"pick": func(opts ...string) (string, error) {
		if len(opts) == 0 {
			return "", fmt.Errorf("pick: needs at least one option")
		}
		return opts[mrand.IntN(len(opts))], nil
	},
	"now": func() int64 { return time.Now().UnixMilli() },
}

func uuid() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// T is a parsed template. Static strings render without template overhead.
type T struct {
	raw string
	t   *template.Template
}

// Parse compiles s. Strings without "{{" are static.
func Parse(s string) (*T, error) {
	if !strings.Contains(s, "{{") {
		return &T{raw: s}, nil
	}
	t, err := template.New("").Funcs(funcs).Option("missingkey=error").Parse(s)
	if err != nil {
		return nil, err
	}
	out := &T{raw: s, t: t}
	if _, err := out.Render(); err != nil { // surface runtime errors (e.g. bad rand bounds) up front
		return nil, err
	}
	return out, nil
}

// MustParse is Parse that panics; for tests and constants.
func MustParse(s string) *T {
	t, err := Parse(s)
	if err != nil {
		panic(err)
	}
	return t
}

// Static reports whether the template has no dynamic parts.
func (t *T) Static() bool { return t.t == nil }

// Raw returns the source text.
func (t *T) Raw() string { return t.raw }

// Render produces one instance of the template.
func (t *T) Render() (string, error) {
	if t.t == nil {
		return t.raw, nil
	}
	var sb strings.Builder
	if err := t.t.Execute(&sb, nil); err != nil {
		return "", err
	}
	return sb.String(), nil
}
