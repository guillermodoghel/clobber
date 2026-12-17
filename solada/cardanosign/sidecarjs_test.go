package cardanosign

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestSidecarJS runs the sidecar's own test suite through node's built in test
// runner. It needs no node_modules and no network: sidecar/test/input.test.js
// only touches node builtins and the dependency free input.js, and index.js
// loads lucid lazily so the input contract is reachable without it.
//
// It skips cleanly when node is not installed, which is the normal case in CI
// containers that only carry the Go toolchain.
func TestSidecarJS(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed, skipping the sidecar javascript tests")
	}

	dir, err := filepath.Abs("sidecar")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "index.js")); err != nil {
		t.Fatalf("sidecar script: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	cmd := exec.CommandContext(ctx, node, "--test", "--test-reporter=tap")
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node --test in %s failed: %v\n%s", dir, err, out)
	}
	if !strings.Contains(string(out), "# fail 0") {
		t.Errorf("node --test reported failures:\n%s", out)
	}
}

// The Go constant and the javascript constant have to agree: the label the
// sidecar stamps is the label Status searches.
func TestSidecarMetadataLabelMatchesGo(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("sidecar", "input.js"))
	if err != nil {
		t.Fatal(err)
	}
	want := `const DEFAULT_METADATA_LABEL = "` + DefaultMetadataLabel + `";`
	if !strings.Contains(string(raw), want) {
		t.Errorf("sidecar/input.js does not define %s", want)
	}
}
