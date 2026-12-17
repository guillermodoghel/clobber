// Package meter counts a window of trades out of a journal, which is the number the invoice
// reads. It is the authority; the cell's clobber_trades_total counter is the screen's.
//
// The counting rule is the contract's: one match is ONE trade, both legs together, so this counts
// engine.EvTrade and never engine.EvFill (the engine mints one Trade and two Fills per match). A
// trade belongs to the UTC month of its Event.At, which is the IssuedAt the gateway stamped on the
// causing command before journaling it, so the attribution is in the log and replays.
//
// Why a replay rather than a scan: the journal holds commands, not events, and one place_order can
// cross zero, one or twenty resting orders. The number is only knowable by applying the commands.
// That is not a cost to apologise for, it is the product. The engine is pure, deterministic and
// clock free, so a customer handed the same bytes and the same build runs the same replay and gets
// the same integer, and Digest is the one string the two sides compare.
//
// Two rules keep the number honest, and both are refusals rather than a smaller number:
//
//   - Trades are counted only when Apply returns a nil error. engine.ErrIdemReplay answers a
//     retry with the STORED events of the original occurrence, so counting them would bill a
//     client's retry twice.
//   - A window the directory cannot cover is reported as uncovered, with the reason. A partial
//     log rebuilds a book that never existed, and a count taken off it is wrong quietly.
package meter

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/journal"
)

// Window is the half open span [From, To) a count covers, in UTC.
type Window struct {
	From, To time.Time
}

// Month parses "2006-01" into the UTC month it names.
func Month(s string) (Window, error) {
	t, err := time.Parse("2006-01", s)
	if err != nil {
		return Window{}, fmt.Errorf("meter: %q is not a month in the form 2006-01: %w", s, err)
	}
	from := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
	return Window{From: from, To: from.AddDate(0, 1, 0)}, nil
}

// String renders the window the way the invoice names it.
func (w Window) String() string {
	return w.From.UTC().Format(time.RFC3339) + " .. " + w.To.UTC().Format(time.RFC3339)
}

// Count is one tenant's trades in the window, with the sequence span they were minted in. The
// span is evidence, not identity: it is what lets somebody find the commands behind the number.
type Count struct {
	Tenant   engine.TenantID
	Trades   int64
	FirstSeq uint64
	LastSeq  uint64
}

// Result is one run of the meter over one directory.
type Result struct {
	Window           Window
	BehaviourVersion uint32
	// StoodOn is the snapshot sequence the replay started from, or zero when it replayed the
	// log from its origin.
	StoodOn uint64
	// FirstSeq and LastSeq bound what was actually replayed, Commands counts it, and FirstAt and
	// LastAt are the IssuedAt of its ends: the four numbers that say what the replay saw.
	FirstSeq, LastSeq uint64
	Commands          int64
	FirstAt, LastAt   int64
	// Covered is false when the replay could not reach back to the window's start. Coverage then
	// says why, in a sentence a human acts on.
	Covered  bool
	Coverage string
	// Tenants holds every tenant that traded in the window, sorted, and Total is their sum.
	Tenants []Count
	Total   int64
}

// digestVersion prefixes the canonical form, so a later change to what the digest commits to is a
// visibly different string rather than a silently different number.
const digestVersion = "clobber-meter/1"

// Digest is the fingerprint the two sides of an invoice compare: sha256 over a canonical
// rendering of the window, the behaviour version, each tenant's count with its sequence span, and
// the total.
//
// What it deliberately leaves out is the directory, the snapshot the replay stood on, the span
// replayed and the build. Two honest runs of the same window can differ in every one of those:
// ours stands on a snapshot from the cell, the customer's replays a copy from the origin. If any
// of them entered the digest, two correct answers would disagree, which is exactly the thing a
// digest is for ruling out.
func (r Result) Digest() string {
	var b strings.Builder
	b.WriteString(digestVersion)
	b.WriteString("\n")
	fmt.Fprintf(&b, "window\t%s\t%s\n",
		r.Window.From.UTC().Format(time.RFC3339Nano), r.Window.To.UTC().Format(time.RFC3339Nano))
	fmt.Fprintf(&b, "behaviour\t%d\n", r.BehaviourVersion)
	for _, c := range r.Tenants {
		if c.Trades == 0 {
			continue
		}
		fmt.Fprintf(&b, "tenant\t%s\t%d\t%d\t%d\n", string(c.Tenant), c.Trades, c.FirstSeq, c.LastSeq)
	}
	fmt.Fprintf(&b, "total\t%d\n", r.Total)
	sum := sha256.Sum256([]byte(b.String()))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// predatesWindow reports whether a snapshot at sequence s folded in nothing that belongs to a
// window opening at fromNanos.
//
// The exact question is about command s, the last one the snapshot includes: if it was issued
// before the window opens, so was everything below it, and a replay from s cannot miss a trade
// inside the window. When command s is no longer in this directory (local retention took the
// segment it lived in, which is the ordinary state of a box that has been up a while), the
// question is asked of command s+1 instead. That is the stricter test of the two, since a
// snapshot whose NEXT command predates the window certainly predates it too, and being stricter
// costs a longer replay rather than a wrong number.
func predatesWindow(jr *journal.Journal, s uint64, fromNanos int64) (bool, error) {
	probe := jr.Tail(s - 1)
	cmd, ok, err := probe.Next()
	probe.Close()
	if err != nil {
		return false, err
	}
	if ok && cmd.Seq == s {
		return cmd.IssuedAt < fromNanos, nil
	}
	next := jr.Tail(s)
	cmd, ok, err = next.Next()
	next.Close()
	if err != nil {
		return false, err
	}
	return ok && cmd.IssuedAt < fromNanos, nil
}

// Run counts the window in the journal directory dir. It opens nothing for writing and starts no
// engine of its own beyond the pure state it replays into, so it is safe to run beside a serving
// cell, and safe to run on a directory a restore just laid down.
func Run(ctx context.Context, dir string, w Window) (*Result, error) {
	if !w.To.After(w.From) {
		return nil, fmt.Errorf("meter: the window %s ends at or before it starts", w)
	}
	jr, err := journal.OpenReadOnly(dir)
	if err != nil {
		return nil, err
	}
	defer jr.Close()
	// The tail scan behind LastSeq is lazy, so a corrupt tail (not the ordinary torn tail of a
	// live cell mid-append) surfaces here rather than halfway through a count.
	if err := jr.LastSeqErr(); err != nil {
		return nil, err
	}

	floor, err := journal.FloorSeq(dir)
	if err != nil {
		return nil, err
	}
	snaps, err := journal.Snapshots(dir)
	if err != nil {
		return nil, err
	}

	res := &Result{Window: w, BehaviourVersion: engine.BehaviourVersion}
	st := engine.NewState()
	from := uint64(0)

	// Which snapshot to stand on is decided by TIME, not by sequence, because the window is a
	// span of time while the log is indexed by sequence. The probe is cheap and exact: read the
	// last command the snapshot includes, and if it was issued before the window opens, then
	// everything the snapshot folded in predates the window and standing on it can lose nothing.
	// Newest first, so the replay is the shortest one that still covers the window.
	for i := len(snaps) - 1; i >= 0; i-- {
		s := journal.SnapshotSeq(snaps[i])
		if s == 0 || s+1 < floor {
			// Nothing in it, or the commands after it are gone from this directory, so it
			// cannot be continued from here.
			continue
		}
		before, perr := predatesWindow(jr, s, w.From.UnixNano())
		if perr != nil {
			return nil, perr
		}
		if !before {
			continue
		}
		f, oerr := os.Open(snaps[i])
		if oerr != nil {
			return nil, oerr
		}
		restored, rseq, rerr := engine.RestoreStateKeysOnly(f)
		f.Close()
		if rerr != nil {
			return nil, fmt.Errorf("meter: the snapshot %s does not restore: %w", snaps[i], rerr)
		}
		st, from = restored, rseq
		res.StoodOn = rseq
		break
	}

	// Coverage. Standing on a snapshot whose next command predates the window means the window's
	// start is inside what will be replayed. Replaying from the origin covers everything by
	// definition. Anything else is a directory that cannot answer, and it says so.
	switch {
	case res.StoodOn > 0:
		res.Covered = true
	case floor <= 1:
		res.Covered = true
	default:
		res.Coverage = fmt.Sprintf(
			"this directory starts at sequence %d and holds no snapshot that predates %s, so the "+
				"window cannot be replayed from here: restore the window from the bucket first",
			floor, w.From.UTC().Format(time.RFC3339))
	}
	if !res.Covered {
		return res, nil
	}

	byTenant := map[engine.TenantID]*Count{}
	tail := jr.Tail(from)
	defer tail.Close()
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		cmd, ok, err := tail.Next()
		if err != nil {
			return nil, err
		}
		if !ok {
			// End of the durable log. A live cell may append more a moment from now; a count is
			// of a closed window, so what is on disk when it runs is what it counts.
			break
		}
		events, aerr := st.Apply(cmd)
		res.Commands++
		if res.FirstSeq == 0 {
			res.FirstSeq, res.FirstAt = cmd.Seq, cmd.IssuedAt
		}
		res.LastSeq, res.LastAt = cmd.Seq, cmd.IssuedAt
		if aerr != nil {
			// Refusals and idempotent replays both land here. Neither mints anything new, and
			// the replay's events belong to an occurrence that was already counted.
			continue
		}
		for _, ev := range events {
			if ev.Kind() != engine.EvTrade {
				continue
			}
			// The window is filtered per event rather than per command, and the replay never
			// stops early, because IssuedAt is stamped by concurrent request goroutines racing
			// into one group commit: it is not monotonic in sequence, so an early stop at the
			// first command past the window would drop trades behind it.
			if ev.At < w.From.UnixNano() || ev.At >= w.To.UnixNano() {
				continue
			}
			c := byTenant[ev.Tenant]
			if c == nil {
				c = &Count{Tenant: ev.Tenant, FirstSeq: cmd.Seq}
				byTenant[ev.Tenant] = c
			}
			c.Trades++
			c.LastSeq = cmd.Seq
			res.Total++
		}
	}

	res.Tenants = make([]Count, 0, len(byTenant))
	for _, c := range byTenant {
		res.Tenants = append(res.Tenants, *c)
	}
	sort.Slice(res.Tenants, func(i, j int) bool { return res.Tenants[i].Tenant < res.Tenants[j].Tenant })
	return res, nil
}
