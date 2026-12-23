package driver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/bograh/chokepoint/internal/config"
)

func TestPickerWeights(t *testing.T) {
	p, err := NewPicker([]Op{{Name: "a", Weight: 3}, {Name: "b", Weight: 1}, {Name: "never", Weight: 0}})
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	const n = 40000
	for i := 0; i < n; i++ {
		counts[p.Pick().Name]++
	}
	if counts["never"] != 0 {
		t.Errorf("zero-weight op picked %d times", counts["never"])
	}
	if frac := float64(counts["a"]) / n; frac < 0.72 || frac > 0.78 {
		t.Errorf("a picked %.3f of the time, want ~0.75", frac)
	}
	if _, err := NewPicker([]Op{{Name: "z", Weight: 0}}); err == nil {
		t.Error("expected error for all-zero weights")
	}
}

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

func TestClassify(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{nil, ""},
		{context.DeadlineExceeded, "timeout"},
		{fmt.Errorf("wrapped: %w", context.DeadlineExceeded), "timeout"},
		{os.ErrDeadlineExceeded, "timeout"},
		{context.Canceled, "canceled"},
		{&net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}, "conn_refused"},
		{&net.OpError{Op: "read", Err: syscall.ECONNRESET}, "conn_reset"},
		{io.ErrUnexpectedEOF, "eof"},
		{timeoutErr{}, "timeout"},
		{&net.DNSError{Err: "no such host", Name: "x"}, "dns"},
		{&KindError{Kind: "http_503", Err: &StatusError{503}}, "http_503"},
		{errors.New("boom"), "error"},
	}
	for _, c := range cases {
		if got := Classify(c.err); got != c.want {
			t.Errorf("Classify(%v) = %q, want %q", c.err, got, c.want)
		}
	}
}

func httpScenario(t *testing.T, reqs ...config.HTTPRequest) *config.HTTPTarget {
	t.Helper()
	sc := &config.Scenario{
		Stages:  []config.Stage{{Duration: config.Duration(time.Second), Concurrency: 1}},
		Targets: config.Targets{HTTP: &config.HTTPTarget{Requests: reqs}},
	}
	sc.ApplyDefaults()
	if err := sc.Validate(); err != nil {
		t.Fatal(err)
	}
	return sc.Targets.HTTP
}

func TestHTTPDriver(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.Path+" "+r.Header.Get("X-Id")+" "+string(body))
		mu.Unlock()
		switch r.URL.Path {
		case "/fail":
			w.WriteHeader(503)
		case "/redirect":
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
		case "/created":
			w.WriteHeader(201)
		default:
			fmt.Fprint(w, strings.Repeat("x", 4096))
		}
	}))
	defer srv.Close()

	d, err := NewHTTP(httpScenario(t,
		config.HTTPRequest{Name: "ok", URL: srv.URL + "/item/{{rand 7 7}}", Method: "POST", Body: `{"n":{{rand 1 1}}}`, Headers: map[string]string{"X-Id": "id-{{rand 3 3}}"}},
		config.HTTPRequest{Name: "fail", URL: srv.URL + "/fail"},
		config.HTTPRequest{Name: "redirect", URL: srv.URL + "/redirect"},
		config.HTTPRequest{Name: "strict", URL: srv.URL + "/created", ExpectStatus: []int{200}},
	))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	ctx := context.Background()
	if err := d.Ping(ctx); err != nil {
		t.Fatalf("ping: %v", err)
	}
	ops := map[string]Op{}
	for _, op := range d.Ops() {
		ops[op.Name] = op
	}

	if err := ops["ok"].Exec(ctx); err != nil {
		t.Fatalf("ok: %v", err)
	}
	if got := Classify(ops["fail"].Exec(ctx)); got != "http_503" {
		t.Errorf("fail classified as %q", got)
	}
	if err := ops["redirect"].Exec(ctx); err != nil {
		t.Errorf("redirect (3xx is success, not followed): %v", err)
	}
	if got := Classify(ops["strict"].Exec(ctx)); got != "http_201" {
		t.Errorf("expect_status mismatch classified as %q", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if seen[0] != `POST /item/7 id-3 {"n":1}` {
		t.Errorf("templated request = %q", seen[0])
	}
	for _, s := range seen {
		if strings.Contains(s, "elsewhere") {
			t.Error("redirect was followed")
		}
	}
}

func TestHTTPTimeoutAndPingFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	d, err := NewHTTP(httpScenario(t, config.HTTPRequest{URL: srv.URL}))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if got := Classify(d.Ops()[0].Exec(ctx)); got != "timeout" {
		t.Errorf("slow request classified as %q", got)
	}

	// A port nothing listens on.
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := l.Addr().String()
	l.Close()
	d2, _ := NewHTTP(httpScenario(t, config.HTTPRequest{URL: "http://" + addr + "/"}))
	defer d2.Close()
	if err := d2.Ping(context.Background()); err == nil || !strings.Contains(err.Error(), "cannot reach") {
		t.Errorf("ping should fail, got %v", err)
	}
	if got := Classify(d2.Ops()[0].Exec(context.Background())); got != "conn_refused" {
		t.Errorf("refused classified as %q", got)
	}
}

func TestHTTPBadTemplate(t *testing.T) {
	_, err := NewHTTP(httpScenario(t, config.HTTPRequest{URL: "http://x/{{nope}}"}))
	if err == nil {
		t.Fatal("expected template error")
	}
}
