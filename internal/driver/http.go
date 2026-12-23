package driver

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/bograh/chokepoint/internal/config"
	"github.com/bograh/chokepoint/internal/metrics"
	"github.com/bograh/chokepoint/internal/tmpl"
)

// StatusError reports an unexpected HTTP status.
type StatusError struct{ Code int }

func (e *StatusError) Error() string { return fmt.Sprintf("unexpected status %d", e.Code) }

// HTTPDriver issues templated HTTP requests.
type HTTPDriver struct {
	client *http.Client
	ops    []Op
	urls   []*tmpl.T
}

type httpTemplate struct {
	method  string
	url     *tmpl.T
	body    *tmpl.T
	headers map[string]*tmpl.T
	expect  []int
}

// NewHTTP builds an HTTP driver. Connections are pooled generously so the
// client never becomes the bottleneck it is trying to measure.
func NewHTTP(cfg *config.HTTPTarget) (*HTTPDriver, error) {
	transport := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		DialContext:         (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConns:        0, // unlimited
		MaxIdleConnsPerHost: 10_000,
		IdleConnTimeout:     90 * time.Second,
		ForceAttemptHTTP2:   true,
	}
	d := &HTTPDriver{client: &http.Client{
		Transport: transport,
		// Per-op timeouts come from the context; don't follow redirects so
		// the measured latency is one round trip.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	for i, r := range cfg.Requests {
		t := httpTemplate{method: r.Method, expect: r.ExpectStatus, headers: map[string]*tmpl.T{}}
		var err error
		if t.url, err = tmpl.Parse(r.URL); err != nil {
			return nil, fmt.Errorf("http request %d url: %w", i, err)
		}
		if t.body, err = tmpl.Parse(r.Body); err != nil {
			return nil, fmt.Errorf("http request %d body: %w", i, err)
		}
		for k, v := range r.Headers {
			if t.headers[k], err = tmpl.Parse(v); err != nil {
				return nil, fmt.Errorf("http request %d header %s: %w", i, k, err)
			}
		}
		d.ops = append(d.ops, Op{Name: r.Name, Weight: r.Weight, Exec: d.exec(t)})
		d.urls = append(d.urls, t.url)
	}
	return d, nil
}

func (d *HTTPDriver) exec(t httpTemplate) func(context.Context) error {
	return func(ctx context.Context) error {
		u, err := t.url.Render()
		if err != nil {
			return &KindError{Kind: "template", Err: err}
		}
		body, err := t.body.Render()
		if err != nil {
			return &KindError{Kind: "template", Err: err}
		}
		var rdr io.Reader
		if body != "" {
			rdr = strings.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, t.method, u, rdr)
		if err != nil {
			return &KindError{Kind: "request", Err: err}
		}
		for k, v := range t.headers {
			hv, err := v.Render()
			if err != nil {
				return &KindError{Kind: "template", Err: err}
			}
			req.Header.Set(k, hv)
		}
		resp, err := d.client.Do(req)
		if err != nil {
			return err
		}
		// Drain so the connection is reused and full transfer time is measured.
		_, copyErr := io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if !statusOK(resp.StatusCode, t.expect) {
			return &KindError{Kind: fmt.Sprintf("http_%d", resp.StatusCode), Err: &StatusError{Code: resp.StatusCode}}
		}
		return copyErr
	}
}

func statusOK(code int, expect []int) bool {
	if len(expect) > 0 {
		return slices.Contains(expect, code)
	}
	return code >= 200 && code < 400
}

// Layer implements Driver.
func (d *HTTPDriver) Layer() metrics.Layer { return metrics.HTTP }

// Ops implements Driver.
func (d *HTTPDriver) Ops() []Op { return d.ops }

// Ping checks that every distinct host is reachable over TCP. It does not
// issue requests, since those may have side effects.
func (d *HTTPDriver) Ping(ctx context.Context) error {
	seen := map[string]bool{}
	var dialer net.Dialer
	for _, ut := range d.urls {
		raw, err := ut.Render()
		if err != nil {
			return err
		}
		u, err := url.Parse(raw)
		if err != nil {
			return err
		}
		host := u.Host
		if u.Port() == "" {
			port := "80"
			if u.Scheme == "https" {
				port = "443"
			}
			host = net.JoinHostPort(u.Hostname(), port)
		}
		if seen[host] {
			continue
		}
		seen[host] = true
		conn, err := dialer.DialContext(ctx, "tcp", host)
		if err != nil {
			return fmt.Errorf("http: cannot reach %s: %w", host, err)
		}
		conn.Close()
	}
	return nil
}

// Close implements Driver.
func (d *HTTPDriver) Close() error {
	d.client.CloseIdleConnections()
	return nil
}
