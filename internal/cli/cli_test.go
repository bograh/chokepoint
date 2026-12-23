package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bograh/chokepoint/examples"
	"github.com/bograh/chokepoint/internal/config"
)

func run(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code := Execute(args, &out, &errOut)
	return code, out.String(), errOut.String()
}

func TestEmbeddedExampleIsValid(t *testing.T) {
	if _, err := config.Parse(examples.Scenario); err != nil {
		t.Fatalf("examples/scenario.yaml is invalid: %v", err)
	}
}

func TestInitThenValidate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.yaml")

	code, out, stderr := run(t, "init", path)
	if code != 0 || !strings.Contains(out, "wrote") {
		t.Fatalf("init: code=%d out=%q err=%q", code, out, stderr)
	}
	if code, _, stderr := run(t, "init", path); code == 0 || !strings.Contains(stderr, "already exists") {
		t.Fatalf("second init should refuse: code=%d err=%q", code, stderr)
	}
	if code, _, _ := run(t, "init", "--force", path); code != 0 {
		t.Fatal("init --force should overwrite")
	}

	code, out, stderr = run(t, "validate", "-f", path)
	if code != 0 {
		t.Fatalf("validate: code=%d err=%q", code, stderr)
	}
	for _, want := range []string{"STAGE", "stage-4", "canary @ 5/s", "list-products", "scenario is valid"} {
		if !strings.Contains(out, want) {
			t.Errorf("validate output missing %q:\n%s", want, out)
		}
	}
}

func TestValidateReportsErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.yaml")
	if err := os.WriteFile(path, []byte("name: x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, _, stderr := run(t, "validate", "-f", path)
	if code == 0 || !strings.Contains(stderr, "at least one stage") {
		t.Fatalf("code=%d err=%q", code, stderr)
	}
}

func TestVersion(t *testing.T) {
	code, out, _ := run(t, "version")
	if code != 0 || !strings.Contains(out, "chokepoint dev") {
		t.Fatalf("code=%d out=%q", code, out)
	}
}
