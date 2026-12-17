package journal

import (
	"encoding/binary"
	"hash/crc32"
	"os"
	"path/filepath"
	"testing"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/internal/wire"
)

// Old segments stay readable forever: that is the format's own first rule. This test crafts a
// format 2 segment byte for byte, following the documented layout (header fields, then kind,
// then body, with no idempotency fields), which is exactly what the pre-3 code path wrote. The
// format 3 build has to read it back with the absent fields empty, and has to seal it rather
// than append format 3 records into a file that declares format 2.
func format2Record(t *testing.T, seq uint64, body engine.CommandBody, encode func(e *wire.Encoder)) []byte {
	t.Helper()
	e := wire.Encoder{}
	e.Uint(seq)
	e.Str("env_sandbox")
	e.Int(1754006400123456789)
	e.Str("req_7f3c1a90")
	e.Uint(uint64(body.Kind()))
	encode(&e)

	framed := make([]byte, 8, 8+len(e.B))
	binary.LittleEndian.PutUint32(framed[0:4], uint32(len(e.B)))
	binary.LittleEndian.PutUint32(framed[4:8], crc32.Checksum(e.B, crcTable))
	return append(framed, e.B...)
}

func TestFormatTwoSegmentStillDecodes(t *testing.T) {
	dir := t.TempDir()

	segment := make([]byte, 0, 256)
	segment = append(segment, magic...)
	segment = append(segment, 2) // the old format version, verbatim
	segment = binary.LittleEndian.AppendUint32(segment, engine.BehaviourVersion)
	segment = binary.LittleEndian.AppendUint64(segment, 1)
	segment = append(segment, format2Record(t, 1,
		engine.CreateAccount{Account: "acc_1", Reference: "user_alice"},
		func(e *wire.Encoder) {
			e.Str("acc_1")
			e.Str("user_alice")
		})...)
	segment = append(segment, format2Record(t, 2,
		engine.Credit{Account: "acc_1", Currency: "USDC", Amount: 100000, Reason: "top up"},
		func(e *wire.Encoder) {
			e.Str("acc_1")
			e.Str("USDC")
			e.Int(100000)
			e.Str("top up")
		})...)
	path := filepath.Join(dir, "00000000000000000001"+segmentExt)
	if err := os.WriteFile(path, segment, 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	j, err := Open(dir)
	if err != nil {
		t.Fatalf("open a log ending in a format 2 segment: %v", err)
	}
	defer j.Close()
	if got := j.LastSeq(); got != 2 {
		t.Fatalf("last seq = %d, want 2", got)
	}

	// The new build appends on top, in its own format, with the idempotency header in use.
	appended := credit("acc_1", 5)
	appended.IdemKey = "key-after-upgrade"
	appended.RequestHash = [32]byte{0: 0xaa, 31: 0xbb}
	if seq, err := j.Append(appended); err != nil || seq != 3 {
		t.Fatalf("append after upgrade: seq %d, err %v", seq, err)
	}

	var got []engine.Command
	if err := j.Replay(0, func(c engine.Command) error {
		got = append(got, c)
		return nil
	}); err != nil {
		t.Fatalf("replay across the format boundary: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("replayed %d commands, want 3", len(got))
	}

	// The old records decode exactly, with the absent fields empty.
	if got[0].IdemKey != "" || got[0].RequestHash != [32]byte{} || got[1].IdemKey != "" {
		t.Errorf("format 2 records decoded with idempotency fields: %+v", got[:2])
	}
	if b, ok := got[0].Body.(engine.CreateAccount); !ok || b.Account != "acc_1" || b.Reference != "user_alice" {
		t.Errorf("format 2 create_account = %#v", got[0].Body)
	}
	if b, ok := got[1].Body.(engine.Credit); !ok || b.Amount != 100000 || b.Reason != "top up" {
		t.Errorf("format 2 credit = %#v", got[1].Body)
	}
	// And the new one carries them, from its own format 3 segment.
	if got[2].IdemKey != "key-after-upgrade" || got[2].RequestHash != appended.RequestHash {
		t.Errorf("format 3 record lost its idempotency header: %+v", got[2])
	}

	// The sealed segment was left alone: the new record lives in a fresh format 3 segment, so no
	// file mixes formats.
	segments, err := j.segments()
	if err != nil {
		t.Fatalf("segments: %v", err)
	}
	if len(segments) != 2 {
		t.Fatalf("segments = %d, want 2: the format 2 tail must be sealed, not appended to", len(segments))
	}
	if v, err := segmentFormatVersion(segments[0]); err != nil || v != 2 {
		t.Errorf("old segment version = %d (%v), want 2 untouched", v, err)
	}
	if v, err := segmentFormatVersion(segments[1]); err != nil || v != formatVersion {
		t.Errorf("new segment version = %d (%v), want %d", v, err, formatVersion)
	}
}
