package engine

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"
)

// The snapshot half of docs/KNOWN-ISSUES.md issue 9. The journal refuses a log from another
// behaviour version; a snapshot records the version and restores anyway, and the asymmetry is
// deliberate rather than an oversight, so it is pinned here with the reason attached.

func behaviourTestState(t *testing.T) *State {
	t.Helper()
	s := NewState()
	mustApply(t, s, Command{
		Tenant: "t1", IssuedAt: 1, ID: "c1",
		Body: CreateAccount{Account: "acc_1", Reference: "ref-1"},
	})
	mustApply(t, s, Command{
		Tenant: "t1", IssuedAt: 2, ID: "c2",
		Body: Credit{Account: "acc_1", Currency: "USD", Amount: 100_00},
	})
	return s
}

func TestSnapshotRecordsTheBehaviourVersion(t *testing.T) {
	var buf bytes.Buffer
	if err := behaviourTestState(t).Snapshot(&buf, 7); err != nil {
		t.Fatal(err)
	}

	got, err := SnapshotBehaviourVersion(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if got != BehaviourVersion {
		t.Fatalf("snapshot says behaviour version %d, this build is %d", got, BehaviourVersion)
	}
}

// Reading the version must not require restoring the state. The deploy check and the standby check
// both ask this question about a file they may be about to refuse, and a snapshot of a real cell is
// megabytes of work to decode for a four byte answer.
func TestBehaviourVersionIsReadableFromTheHeaderAlone(t *testing.T) {
	var buf bytes.Buffer
	if err := behaviourTestState(t).Snapshot(&buf, 1); err != nil {
		t.Fatal(err)
	}
	header := buf.Bytes()[:snapshotHeaderLen]

	got, err := SnapshotBehaviourVersion(bytes.NewReader(header))
	if err != nil {
		t.Fatalf("reading the version needed more than the header: %v", err)
	}
	if got != BehaviourVersion {
		t.Fatalf("got %d, want %d", got, BehaviourVersion)
	}
}

// The asymmetry with the journal, stated as a test so that nobody closes it by making both sides
// refuse. A snapshot is a position: it is what the ledger and the books held at one sequence, and
// carrying that onto a new build is the supported upgrade, the one that makes the snapshot the
// version boundary. Refusing here as well would leave no way to deploy a behaviour change at all.
func TestASnapshotFromAnotherBehaviourVersionStillRestores(t *testing.T) {
	var buf bytes.Buffer
	if err := behaviourTestState(t).Snapshot(&buf, 9); err != nil {
		t.Fatal(err)
	}

	raw := append([]byte{}, buf.Bytes()...)
	binary.LittleEndian.PutUint32(raw[len(snapshotMagic)+1:], BehaviourVersion+1)

	restored, seq, err := RestoreState(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("a snapshot from another behaviour version was refused: %v", err)
	}
	if seq != 9 {
		t.Fatalf("restored at sequence %d, want 9", seq)
	}
	if b := restored.Ledger().Balance("t1", "acc_1", Cash("USD")); b.Total != 100_00 {
		t.Fatalf("the state did not survive the restore: total %d", b.Total)
	}

	// And the version is still legible afterwards, which is what lets a deploy check notice that
	// this state came from somewhere else even though it loaded fine.
	got, err := SnapshotBehaviourVersion(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if got != BehaviourVersion+1 {
		t.Fatalf("the recorded version was lost: got %d", got)
	}
}

func TestSnapshotBehaviourVersionRejectsRubbish(t *testing.T) {
	cases := []struct {
		name string
		raw  []byte
		want string
	}{
		{"empty", nil, "too short"},
		{"short", []byte("CLBRSN"), "too short"},
		{"not a snapshot", append([]byte("NOTASNAP"), make([]byte, 9)...), "not a snapshot"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := SnapshotBehaviourVersion(bytes.NewReader(c.raw))
			if err == nil {
				t.Fatal("accepted")
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error should mention %q: %v", c.want, err)
			}
		})
	}

	t.Run("wrong format version", func(t *testing.T) {
		var buf bytes.Buffer
		if err := behaviourTestState(t).Snapshot(&buf, 1); err != nil {
			t.Fatal(err)
		}
		raw := append([]byte{}, buf.Bytes()...)
		raw[len(snapshotMagic)] = snapshotVersion + 1

		_, err := SnapshotBehaviourVersion(bytes.NewReader(raw))
		if err == nil || !strings.Contains(err.Error(), "snapshot version") {
			t.Fatalf("a future format version should be named as such: %v", err)
		}
	})
}
