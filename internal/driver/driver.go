// Package driver implements the HTTP, SQL and Redis operations chokepoint
// executes, plus error classification shared by all of them.
package driver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"sort"
	"syscall"

	"github.com/bograh/chokepoint/internal/config"
	"github.com/bograh/chokepoint/internal/metrics"
)

// Op is one named, weighted operation a driver can execute.
type Op struct {
	Name   string
	Weight int
	Exec   func(ctx context.Context) error
}

// Driver executes operations against one layer.
type Driver interface {
	Layer() metrics.Layer
	Ops() []Op
	// Ping verifies connectivity before the run starts.
	Ping(ctx context.Context) error
	Close() error
}

// Picker selects ops by weight. It is safe for concurrent use.
type Picker struct {
	ops   []Op
	cum   []int
	total int
}

// NewPicker builds a weighted picker; ops with weight <= 0 are never chosen.
func NewPicker(ops []Op) (*Picker, error) {
	p := &Picker{}
	for _, op := range ops {
		if op.Weight <= 0 {
			continue
		}
		p.total += op.Weight
		p.ops = append(p.ops, op)
		p.cum = append(p.cum, p.total)
	}
	if p.total == 0 {
		return nil, errors.New("no operations with positive weight")
	}
	return p, nil
}

// Pick returns a random op, weighted.
func (p *Picker) Pick() Op {
	if len(p.ops) == 1 {
		return p.ops[0]
	}
	n := rand.IntN(p.total)
	i := sort.SearchInts(p.cum, n+1)
	return p.ops[i]
}

// KindError attaches an explicit classification to an error.
type KindError struct {
	Kind string
	Err  error
}

func (e *KindError) Error() string { return e.Kind + ": " + e.Err.Error() }
func (e *KindError) Unwrap() error { return e.Err }

// Classify maps an error to a short, stable label used to group failures in
// reports. It returns "" for nil.
func Classify(err error) string {
	if err == nil {
		return ""
	}
	var ke *KindError
	if errors.As(err, &ke) {
		return ke.Kind
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "conn_refused"
	case errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.EPIPE):
		return "conn_reset"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "eof"
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "timeout"
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return "dns"
	}
	return "error"
}

// New builds the driver for a configured layer.
func New(layer metrics.Layer, sc *config.Scenario) (Driver, error) {
	switch layer {
	case metrics.HTTP:
		return NewHTTP(sc.Targets.HTTP)
	case metrics.SQL:
		return NewSQL(sc.Targets.SQL)
	case metrics.Redis:
		return NewRedis(sc.Targets.Redis)
	}
	return nil, fmt.Errorf("unknown layer %q", layer)
}
