package feed

// Credential resolution for the three ways a connection identifies its environment: an API key
// (ck_), a publishable key (pk_) or a feed token (ft_). Hostname identification is the server's
// job (it happens before any frame); everything here resolves an auth frame.
//
// The design rule: capability is carried by the grant STRUCT, not checked at use sites. A pk_
// resolves to a grant with no account, so a private-channel subscribe fails the account check the
// same way an unauthenticated one does; an ft_ resolves to a grant confined to one market, so
// every other symbol fails resolution. Nothing downstream asks "what kind of credential was
// this".
//
// Feed tokens are stateless: HMAC-SHA256 over a compact payload (tenant, market, expiry, minting
// key hash) with a per-deployment secret. Verification checks the signature, the clock and the
// minting key's liveness in the key view, which is exactly the contract's revocation story:
// tokens are not individually revocable, they expire on their own, and revoking the minting key
// stops new ones (and, here, kills verification of the old ones, which is strictly safer than
// documented). Minting is exposed for M3's POST /v1/feed_tokens and for tests; the endpoint
// itself stays unimplemented, recorded in docs/GAPS.md.

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strings"
	"time"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/gateway"
)

// grant is what a resolved credential allows. The zero grant allows nothing.
type grant struct {
	tenant engine.TenantID
	// account admits the private channels. Empty for pk_, ft_ and hostname-only connections.
	account engine.AccountID
	// market confines the grant to one market (feed tokens). Empty means every market.
	market engine.MarketID
}

func (g grant) identified() bool { return g.tenant != "" }

// resolveAuth turns one auth frame into a grant. A nil error with an unidentified grant never
// happens: every failure is an error, and every error closes 4001 upstream. The failure text
// stays generic on the wire (the close reason names no cause), these errors are for logs.
func (s *Server) resolveAuth(op clientOp, origin string) (grant, [32]byte, error) {
	switch {
	case op.FeedToken != "":
		if op.Key != "" || op.Account != "" {
			return grant{}, [32]byte{}, errAuth("a feed token rides alone")
		}
		g, err := s.verifyFeedToken(op.FeedToken, time.Now())
		if err != nil {
			return grant{}, [32]byte{}, err
		}
		return g, gateway.HashKey(op.FeedToken), nil

	case strings.HasPrefix(op.Key, "pk_test_") || strings.HasPrefix(op.Key, "pk_live_"):
		if op.Account != "" {
			// A publishable key is structurally incapable of naming an account; refusing the
			// frame keeps that a type error rather than a runtime surprise later.
			return grant{}, [32]byte{}, errAuth("a publishable key carries no account")
		}
		hash := gateway.HashKey(op.Key)
		k, ok := s.keys.Lookup(hash)
		if !ok || k.Revoked {
			return grant{}, [32]byte{}, errAuth("unknown or revoked key")
		}
		if origin != "" && s.originAllow != nil &&
			!s.originAllow(engine.TenantID(k.TenantID), origin) {
			return grant{}, [32]byte{}, errAuth("origin not allowed for this key")
		}
		return grant{tenant: engine.TenantID(k.TenantID)}, hash, nil

	case strings.HasPrefix(op.Key, "ck_test_") || strings.HasPrefix(op.Key, "ck_live_"):
		hash := gateway.HashKey(op.Key)
		k, ok := s.keys.Lookup(hash)
		if !ok || k.Revoked {
			return grant{}, [32]byte{}, errAuth("unknown or revoked key")
		}
		g := grant{tenant: engine.TenantID(k.TenantID)}
		if op.Account != "" {
			exists, err := s.reads().AccountExists(gateway.AccountExistsReq{Tenant: g.tenant, Account: engine.AccountID(op.Account)})
			if err != nil {
				return grant{}, [32]byte{}, err
			}
			if !exists.Found {
				return grant{}, [32]byte{}, errAuth("no such account in this environment")
			}
			g.account = engine.AccountID(op.Account)
		}
		return g, hash, nil
	}
	return grant{}, [32]byte{}, errAuth("the auth frame names no credential")
}

type authError string

func (e authError) Error() string { return string(e) }

func errAuth(msg string) error { return authError(msg) }

// feedTokenPayload is what the HMAC covers. Field names are one letter because the token rides
// in every browser connection; nothing parses it but us.
type feedTokenPayload struct {
	Tenant   string `json:"t"`
	Market   string `json:"m"`
	Exp      int64  `json:"e"`  // unix seconds
	MintHash string `json:"kh"` // hex-free: base64 raw of the minting key's hash
}

// MintFeedToken builds an ft_ token: base64url(payload).base64url(hmac) behind the prefix. The
// mint hash ties the token's life to the minting key's; expiry is capped by the caller (the
// contract says 15 minutes).
func MintFeedToken(secret []byte, tenant engine.TenantID, market engine.MarketID,
	mintKeyHash [32]byte, expires time.Time) string {
	payload, err := json.Marshal(feedTokenPayload{
		Tenant:   string(tenant),
		Market:   string(market),
		Exp:      expires.Unix(),
		MintHash: base64.RawURLEncoding.EncodeToString(mintKeyHash[:]),
	})
	if err != nil {
		panic("feed: marshalling a feed token payload: " + err.Error())
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(payload)
	return "ft_" + base64.RawURLEncoding.EncodeToString(payload) +
		"." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// verifyFeedToken checks signature, clock and the minting key's liveness, in that order. A
// server with no secret configured serves no feed tokens.
func (s *Server) verifyFeedToken(token string, now time.Time) (grant, error) {
	if len(s.ftSecret) == 0 {
		return grant{}, errAuth("feed tokens are not enabled on this feed")
	}
	body, ok := strings.CutPrefix(token, "ft_")
	if !ok {
		return grant{}, errAuth("not a feed token")
	}
	payloadB64, sigB64, ok := strings.Cut(body, ".")
	if !ok {
		return grant{}, errAuth("malformed feed token")
	}
	payload, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		return grant{}, errAuth("malformed feed token payload")
	}
	sig, err := base64.RawURLEncoding.DecodeString(sigB64)
	if err != nil {
		return grant{}, errAuth("malformed feed token signature")
	}
	mac := hmac.New(sha256.New, s.ftSecret)
	mac.Write(payload)
	if !hmac.Equal(sig, mac.Sum(nil)) {
		return grant{}, errAuth("feed token signature mismatch")
	}
	var p feedTokenPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return grant{}, errAuth("malformed feed token payload")
	}
	if now.Unix() >= p.Exp {
		return grant{}, errAuth("feed token expired")
	}
	mintHash, err := base64.RawURLEncoding.DecodeString(p.MintHash)
	if err != nil || len(mintHash) != 32 {
		return grant{}, errAuth("malformed feed token mint hash")
	}
	var mh [32]byte
	copy(mh[:], mintHash)
	if k, ok := s.keys.Lookup(mh); !ok || k.Revoked || k.TenantID != p.Tenant {
		return grant{}, errAuth("the minting key is gone")
	}
	return grant{
		tenant: engine.TenantID(p.Tenant),
		market: engine.MarketID(p.Market),
	}, nil
}
