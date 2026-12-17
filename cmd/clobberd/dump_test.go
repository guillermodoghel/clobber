package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/gateway"
)

// -dump prints the tape as JSON lines from the oldest readable sequence, opening nothing for
// writing: the shape an operator reads on a restored directory.
func TestDumpPrintsTheTapeAsJSONLines(t *testing.T) {
	dir := t.TempDir()
	cell, err := gateway.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if _, err := cell.Submit(context.Background(), engine.Command{
			Tenant: "t_dump", ID: engine.CommandID("cmd_" + string(rune('a'+i))),
			Body: engine.CreateAccount{Account: engine.AccountID("acc_" + string(rune('a'+i))), Reference: string(rune('a' + i))},
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := cell.Close(); err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	if err := run(config{journalDir: dir, dump: true, cellID: "c", stdout: &out, stderr: &errOut}); err != nil {
		t.Fatalf("dump: %v (%s)", err, errOut.String())
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 5 {
		t.Fatalf("dump printed %d lines, want 5:\n%s", len(lines), out.String())
	}
	for i, line := range lines {
		var rec struct {
			Seq  uint64 `json:"seq"`
			Kind string `json:"kind"`
			ID   string `json:"id"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("line %d is not JSON: %v: %s", i, err, line)
		}
		if rec.Seq != uint64(i+1) || rec.Kind != "create_account" {
			t.Fatalf("line %d = %+v", i, rec)
		}
	}

	// From a later sequence, fewer lines; from past the end, none and no error.
	out.Reset()
	if err := run(config{journalDir: dir, dump: true, dumpFrom: 4, cellID: "c", stdout: &out, stderr: &errOut}); err != nil {
		t.Fatal(err)
	}
	if n := len(strings.Split(strings.TrimSpace(out.String()), "\n")); n != 2 {
		t.Fatalf("dump from 4 printed %d lines, want 2", n)
	}
	out.Reset()
	if err := run(config{journalDir: dir, dump: true, dumpFrom: 40, cellID: "c", stdout: &out, stderr: &errOut}); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out.String()) != "" {
		t.Fatalf("dump past the end printed %q", out.String())
	}
}
