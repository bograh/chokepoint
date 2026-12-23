package tmpl

import (
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func TestStatic(t *testing.T) {
	tt := MustParse("GET /users/1")
	if !tt.Static() {
		t.Fatal("expected static")
	}
	if s, _ := tt.Render(); s != "GET /users/1" {
		t.Fatalf("render = %q", s)
	}
}

func TestFunctions(t *testing.T) {
	for i := 0; i < 200; i++ {
		s, err := MustParse("{{rand 5 7}}").Render()
		if err != nil {
			t.Fatal(err)
		}
		n, _ := strconv.Atoi(s)
		if n < 5 || n > 7 {
			t.Fatalf("rand out of range: %d", n)
		}
	}
	a, _ := MustParse("{{seq}}").Render()
	b, _ := MustParse("{{seq}}").Render()
	ai, _ := strconv.Atoi(a)
	bi, _ := strconv.Atoi(b)
	if bi <= ai {
		t.Errorf("seq not increasing: %d then %d", ai, bi)
	}
	u, _ := MustParse("{{uuid}}").Render()
	if !regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(u) {
		t.Errorf("bad uuid %q", u)
	}
	r, _ := MustParse("{{randstr 12}}").Render()
	if len(r) != 12 {
		t.Errorf("randstr len = %d", len(r))
	}
	p, _ := MustParse(`{{pick "x" "y"}}`).Render()
	if p != "x" && p != "y" {
		t.Errorf("pick = %q", p)
	}
	n, _ := MustParse("{{now}}").Render()
	if len(n) < 13 {
		t.Errorf("now = %q", n)
	}
}

func TestParseErrors(t *testing.T) {
	for _, s := range []string{"{{rand 1}}", "{{nope}}", "{{rand 9 1}}", "{{pick}}", "{{"} {
		if _, err := Parse(s); err == nil {
			t.Errorf("Parse(%q) should fail", s)
		}
	}
}

func TestMixed(t *testing.T) {
	s, err := MustParse("user:{{rand 1 1}}:{{randstr 3}}").Render()
	if err != nil || !strings.HasPrefix(s, "user:1:") || len(s) != len("user:1:abc") {
		t.Fatalf("render = %q, %v", s, err)
	}
}
