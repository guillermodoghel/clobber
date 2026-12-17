package difftest

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"testing"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
	"github.com/clobberhq/clobber/journal"
)

// Replay is the other half of the determinism gate: not two engines fed the same commands in
// memory, but one engine rebuilt from what is actually on disk.
//
// Three paths have to land on the same state, because the product depends on all three: a cell
// restarting after a crash, a standby following a primary, and a tenant moving between cells.
//
//	journal only            replay every command into an empty engine
//	snapshot plus journal   load a snapshot, replay what came after it
//	the original            the engine that wrote the log in the first place

// live runs a script through a journal and an engine together, the way a cell does: journal first,
// then apply, so nothing is acknowledged that is not already durable.
func live(t *testing.T, dir string, script []engine.CommandBody) (*engine.State, *journal.Journal, [32]byte) {
	t.Helper()
	j, err := journal.Open(dir)
	if err != nil {
		t.Fatalf("open journal: %v", err)
	}
	st := engine.NewState()
	h := sha256.New()

	for i, body := range script {
		cmd := engine.Command{
			Tenant:   propTenant,
			ID:       engine.CommandID(fmt.Sprintf("req_%d", i)),
			IssuedAt: int64(i) * 1_000_000,
			Body:     body,
		}
		if _, err := j.Append(cmd); err != nil {
			t.Fatalf("append: %v", err)
		}
		events, err := st.Apply(cmd)
		hashEvents(h, i, events, err)
	}
	return st, j, [32]byte(h.Sum(nil))
}

func hashEvents(h interface{ Write([]byte) (int, error) }, i int, events []engine.Event, err error) {
	fmt.Fprintf(h, "cmd %d err=%v\n", i, err)
	for _, e := range events {
		fmt.Fprintf(h, "  seq=%d market=%s cause=%s at=%d body=%#v\n",
			e.Seq, e.Market, e.Cause, e.At, e.Body)
	}
}

// replay rebuilds an engine from a journal, optionally starting from a snapshot.
func replay(t *testing.T, j *journal.Journal, snapshot []byte) (*engine.State, [32]byte) {
	t.Helper()
	st := engine.NewState()
	from := uint64(0)
	if snapshot != nil {
		var err error
		st, from, err = engine.RestoreState(bytes.NewReader(snapshot))
		if err != nil {
			t.Fatalf("restore: %v", err)
		}
	}

	h := sha256.New()
	i := 0
	if err := j.Replay(from, func(cmd engine.Command) error {
		events, err := st.Apply(cmd)
		// The command index has to line up with the live run's, or the two hashes would
		// differ for a reason that has nothing to do with state.
		hashEvents(h, int(cmd.Seq)-1, events, err)
		i++
		return nil
	}); err != nil {
		t.Fatalf("replay: %v", err)
	}
	return st, [32]byte(h.Sum(nil))
}

func TestReplayRebuildsTheSameState(t *testing.T) {
	for _, seed := range []int64{1, 7, 99} {
		t.Run(fmt.Sprint("seed ", seed), func(t *testing.T) {
			dir := t.TempDir()
			script := commandScript(seed, 300)

			original, j, liveHash := live(t, dir, script)
			defer j.Close()

			// Path one: nothing but the log.
			rebuilt, replayHash := replay(t, j, nil)
			if got, want := rebuilt.Ledger().Hash(), original.Ledger().Hash(); got != want {
				t.Errorf("replayed ledger hash = %x, want %x", got, want)
			}
			if replayHash != liveHash {
				t.Errorf("replay emitted a different event stream: %x vs %x", replayHash, liveHash)
			}
			if err := engine.CheckInvariants(rebuilt.Ledger(), rebuilt); err != nil {
				t.Errorf("replayed state breaks its invariants: %v", err)
			}
		})
	}
}

// A snapshot plus the tail of the log has to be worth exactly as much as the whole log. This is
// what keeps recovery time bounded once the log is years long.
func TestSnapshotPlusTailEqualsTheWholeLog(t *testing.T) {
	dir := t.TempDir()
	script := commandScript(42, 400)

	// Run the first half, snapshot there, then run the rest.
	half := len(script) / 2
	j, err := journal.Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer j.Close()
	st := engine.NewState()
	var snapshot []byte
	var snapshotSeq uint64

	for i, body := range script {
		cmd := engine.Command{
			Tenant: propTenant, ID: engine.CommandID(fmt.Sprintf("req_%d", i)),
			IssuedAt: int64(i) * 1_000_000, Body: body,
		}
		seq, err := j.Append(cmd)
		if err != nil {
			t.Fatalf("append: %v", err)
		}
		if _, err := st.Apply(cmd); err != nil && fatalError(err) {
			t.Fatalf("apply: %v", err)
		}
		if i == half {
			var buf bytes.Buffer
			if err := st.Snapshot(&buf, seq); err != nil {
				t.Fatalf("snapshot: %v", err)
			}
			snapshot, snapshotSeq = buf.Bytes(), seq
		}
	}

	fromLog, _ := replay(t, j, nil)
	fromSnapshot, _ := replay(t, j, snapshot)

	if got, want := fromSnapshot.Ledger().Hash(), st.Ledger().Hash(); got != want {
		t.Errorf("snapshot plus tail = %x, want the live state %x", got, want)
	}
	if got, want := fromSnapshot.Ledger().Hash(), fromLog.Ledger().Hash(); got != want {
		t.Errorf("snapshot plus tail = %x, whole log = %x", got, want)
	}
	if snapshotSeq == 0 {
		t.Error("the snapshot was taken at sequence zero, so it proved nothing")
	}

	// And the restored state snapshots identically, which is the check a tenant migration runs
	// on the target cell before the routing flip.
	var a, b bytes.Buffer
	if err := st.Snapshot(&a, 0); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if err := fromSnapshot.Snapshot(&b, 0); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if !bytes.Equal(a.Bytes(), b.Bytes()) {
		t.Error("the migrated state does not snapshot to the same bytes")
	}
}

// fatalError tells an ordinary rejection apart from something that should stop everything.
// Generated scripts produce plenty of legitimate rejections and those are part of the replay, but
// every one of them carries a code from the catalog. An error without a code is a bug.
func fatalError(err error) bool {
	return err != nil && errors.CodeOf(err) == ""
}

// API keys are journaled engine state (docs/DECISIONS.md, M1 slice 1), so the failover story has
// to hold for them too: a rebuilt cell must hold the same credentials, revocations included, and
// must have refused the same duplicates the original refused.
func TestAPIKeyCommandsSurviveReplay(t *testing.T) {
	dir := t.TempDir()
	script := []engine.CommandBody{
		engine.CreateAPIKey{
			Key: "key_a", Hash: sha256.Sum256([]byte("s1")),
			Role: engine.KeyRoleAdmin, Live: true,
		},
		// Rejected: duplicate id. The rejection is part of the stream being reproduced.
		engine.CreateAPIKey{
			Key: "key_a", Hash: sha256.Sum256([]byte("s2")), Role: engine.KeyRoleTrading,
		},
		engine.CreateAccount{Account: "acc_1", Reference: "user_1"},
		engine.CreateAPIKey{
			Key: "key_b", Hash: sha256.Sum256([]byte("s3")), Role: engine.KeyRoleReadOnly,
		},
		engine.RevokeAPIKey{Key: "key_b"},
		// Rejected: already revoked, and revoking what never existed.
		engine.RevokeAPIKey{Key: "key_b"},
		engine.RevokeAPIKey{Key: "key_nope"},
	}

	original, j, liveHash := live(t, dir, script)
	defer j.Close()

	rebuilt, replayHash := replay(t, j, nil)
	if replayHash != liveHash {
		t.Errorf("replay emitted a different event stream: %x vs %x", replayHash, liveHash)
	}

	// Key state is not in the ledger, so the proof of equality is the snapshot bytes.
	var a, b bytes.Buffer
	if err := original.Snapshot(&a, 0); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if err := rebuilt.Snapshot(&b, 0); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if !bytes.Equal(a.Bytes(), b.Bytes()) {
		t.Error("the rebuilt state does not snapshot to the same bytes")
	}
}
