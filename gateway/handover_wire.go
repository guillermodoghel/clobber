package gateway

import "github.com/clobberhq/clobber/internal/wire"

// The one read the warm handover adds (CLO-142). A cell's engine can run as two slots of the
// same binary on one box, clobber-engine@a and clobber-engine@b, and the gateway feeds exactly
// one of them. The other, when it is up, is warm: it stood on the newest snapshot, replayed
// the journal, and keeps following the journal's tail (gateway/follower.go), so its state is
// the active slot's state a few milliseconds behind. Promote is how a slot learns it is the
// active one: the gateway asks it at the head of the connect ritual (Gateway.connected), the
// slot stops following the journal, starts its snapshot cadence, and from then on the stream
// on this connection is its only feed. On an already active slot it is a no-op that reports
// so, which is what makes every reconnect of the gateway (its own restart, the engine's)
// safe to run it on.
//
// Kind 48 in internal/boundary/kinds.go. Same codec shape as the sibling *_wire.go files.

// HandoverReads is the read interface of the handover itself. *Gateway has it through
// RemoteReads.
type HandoverReads interface {
	Promote(PromoteReq) (PromoteResp, error)
	Demote(DemoteReq) (DemoteResp, error)
	RecentResults(RecentResultsReq) (RecentResultsResp, error)
}

var _ HandoverReads = (*Cell)(nil)

// PromoteReq tells the slot it is the active engine now.
type PromoteReq struct{}

// PromoteResp is where the slot stands as it becomes active. WasFollowing says the slot was
// warm and stopped following the journal on this call; Promoted says this call is what made
// it active (false: it already was, and nothing changed).
type PromoteResp struct {
	Applied      uint64
	WasFollowing bool
	Promoted     bool
}

// Promote makes this slot the active engine: the follower, if one runs, is stopped and joined
// before the answer, so the position reported is the last one the journal gave it and the
// gateway's stream is the only feed from here on.
func (c *Cell) Promote(PromoteReq) (PromoteResp, error) {
	was, promoted := c.promote()
	applied, err := c.Applied()
	if err != nil {
		return PromoteResp{}, err
	}
	return PromoteResp{Applied: applied, WasFollowing: was, Promoted: promoted}, nil
}

// The codec.

func EncodePromoteReq(dst []byte, r PromoteReq) []byte {
	return encodeTo(dst, r, func(*wire.Encoder, PromoteReq) {})
}

func DecodePromoteReq(src []byte) (PromoteReq, error) {
	return decodeFrom(src, "PromoteReq", func(*wire.Decoder) PromoteReq { return PromoteReq{} })
}

func EncodePromoteResp(dst []byte, r PromoteResp) []byte {
	return encodeTo(dst, r, func(e *wire.Encoder, r PromoteResp) {
		e.Uint(r.Applied)
		e.Bool(r.WasFollowing)
		e.Bool(r.Promoted)
	})
}

func DecodePromoteResp(src []byte) (PromoteResp, error) {
	return decodeFrom(src, "PromoteResp", func(d *wire.Decoder) PromoteResp {
		var r PromoteResp
		r.Applied = d.Uint()
		r.WasFollowing = d.Bool()
		r.Promoted = d.Bool()
		return r
	})
}

// Demote is Promote's inverse (CLO-163): the gateway sends it to the slot it is retiring,
// right before switchTo closes that connection, so a rollback inside the grace period is
// another handover instead of a cold start. It stops the snapshot cadence (only the active
// slot snapshots, DECISIONS 2026-09-04 "Dos slots de engine y el handover caliente"), clears
// promoted, and follows the journal again from wherever this slot currently stands. An error
// here is logged and never fails the handover that triggered it (gateway/handover.go): the old
// slot's fate does not decide the new one's.
//
// Kind 49 in internal/boundary/kinds.go. Same codec shape as Promote.

// DemoteReq carries nothing: the slot demotes itself, from its own current position.
type DemoteReq struct{}

// DemoteResp is where the slot stands as it becomes warm again. WasActive says the slot was
// the active engine before this call (false means it was already warm, and Demote did
// nothing but report so: idempotent).
type DemoteResp struct {
	Applied   uint64
	WasActive bool
}

// Demote makes this slot warm again: the inverse of Promote. Idempotent on an already warm
// slot.
func (c *Cell) Demote(DemoteReq) (DemoteResp, error) {
	wasActive, err := c.demote()
	if err != nil {
		return DemoteResp{}, err
	}
	applied, err := c.Applied()
	if err != nil {
		return DemoteResp{}, err
	}
	return DemoteResp{Applied: applied, WasActive: wasActive}, nil
}

// The codec.

func EncodeDemoteReq(dst []byte, r DemoteReq) []byte {
	return encodeTo(dst, r, func(*wire.Encoder, DemoteReq) {})
}

func DecodeDemoteReq(src []byte) (DemoteReq, error) {
	return decodeFrom(src, "DemoteReq", func(*wire.Decoder) DemoteReq { return DemoteReq{} })
}

func EncodeDemoteResp(dst []byte, r DemoteResp) []byte {
	return encodeTo(dst, r, func(e *wire.Encoder, r DemoteResp) {
		e.Uint(r.Applied)
		e.Bool(r.WasActive)
	})
}

func DecodeDemoteResp(src []byte) (DemoteResp, error) {
	return decodeFrom(src, "DemoteResp", func(d *wire.Decoder) DemoteResp {
		var r DemoteResp
		r.Applied = d.Uint()
		r.WasActive = d.Bool()
		return r
	})
}

// The pre-handover differential check (CLO-164). Kind 50. Before Handover moves the stream, it
// asks both the active slot and the new one for their answers over the same tail of seqs and
// compares them: this is what catches a new engine binary that behaves differently on a command
// it already applied, a bug or an unbumped BehaviourVersion, while zero traffic has moved yet.
//
// RecentResultsReq asks for every seq the ring still holds in [From, To]; a seq the ring evicted
// is silently absent from the response rather than an error, because a ring miss on either side
// is expected (the two slots do not evict in lockstep) and is not itself a divergence.
type RecentResultsReq struct {
	From uint64
	To   uint64
}

// RecentResult is one seq's answer, reduced to what a comparison needs: the refusal's code
// (empty when the command applied clean) and a hash of its encoded events in order. Two engines
// may word a refusal differently without disagreeing about what happened, so the code is what is
// compared, never the message.
type RecentResult struct {
	Seq        uint64
	Refusal    string
	EventsHash uint64
}

// RecentResultsResp carries one RecentResult per seq the ring held, in ascending seq order.
type RecentResultsResp struct {
	Entries []RecentResult
}

func EncodeRecentResultsReq(dst []byte, r RecentResultsReq) []byte {
	return encodeTo(dst, r, func(e *wire.Encoder, r RecentResultsReq) {
		e.Uint(r.From)
		e.Uint(r.To)
	})
}

func DecodeRecentResultsReq(src []byte) (RecentResultsReq, error) {
	return decodeFrom(src, "RecentResultsReq", func(d *wire.Decoder) RecentResultsReq {
		var r RecentResultsReq
		r.From = d.Uint()
		r.To = d.Uint()
		return r
	})
}

func EncodeRecentResultsResp(dst []byte, r RecentResultsResp) []byte {
	return encodeTo(dst, r, func(e *wire.Encoder, r RecentResultsResp) {
		e.Uint(uint64(len(r.Entries)))
		for _, ent := range r.Entries {
			e.Uint(ent.Seq)
			e.Str(ent.Refusal)
			e.Uint(ent.EventsHash)
		}
	})
}

func DecodeRecentResultsResp(src []byte) (RecentResultsResp, error) {
	return decodeFrom(src, "RecentResultsResp", func(d *wire.Decoder) RecentResultsResp {
		var r RecentResultsResp
		n := d.Count()
		if d.Err != nil || n == 0 {
			return r
		}
		r.Entries = make([]RecentResult, 0, wire.PreallocClamp(n))
		for i := uint64(0); i < n && d.Err == nil; i++ {
			var ent RecentResult
			ent.Seq = d.Uint()
			ent.Refusal = d.Str()
			ent.EventsHash = d.Uint()
			r.Entries = append(r.Entries, ent)
		}
		return r
	})
}
