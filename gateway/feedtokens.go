package gateway

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/clobberhq/clobber/engine"
	"github.com/clobberhq/clobber/errors"
)

// POST /v1/feed_tokens: a short lived, read only credential for one market, minted by the
// backend and handed to a browser. Any key role may mint one, read_only included: that is the
// contract's own sentence, because the token grants strictly less than the weakest key.
//
// The token format and its verification live in the feed package (the feed is the only thing
// that ever reads one); the gateway holds a minting closure injected at composition time, which
// is also what keeps the two packages from importing each other. Without a configured secret
// the route is absent and the catch-all answers the documented 501.

// FeedTokenTTL is the contract's fifteen minutes.
const FeedTokenTTL = 15 * time.Minute

// FeedTokenMinter builds one token. clobberd injects feed.MintFeedToken behind this.
type FeedTokenMinter func(tenant engine.TenantID, market engine.MarketID,
	mintKeyHash [32]byte, expires time.Time) string

// feedTokenPayload mirrors feed.feedTokenPayload's wire shape (the "t" field only matters here).
// The two packages cannot share the type (feed imports gateway, so gateway cannot import feed
// back), so this is a deliberate duplicate of the on-wire JSON keys, not the source of truth for
// them: feed/credential.go owns the format and its signature.
type feedTokenPayload struct {
	Tenant string `json:"t"`
}

// FeedTokenTenant reads the tenant out of an ft_ token's plaintext half, without the secret and
// without checking the signature, expiry or anything else. It exists so a router can pick a cell
// for a WebSocket by its first frame before it ever holds that cell's secret. This is a routing
// hint only, never an authorization: a tampered or expired token still decodes to whatever
// tenant its plaintext claims, and the feed is the only thing that verifies the signature before
// granting anything. Tokens live 15 minutes, so there is no compatibility window to worry about:
// a token minted before a payload format change simply fails verification at the feed after the
// change ships, the same outcome as it aging out on its own.
func FeedTokenTenant(token string) (engine.TenantID, bool) {
	body, ok := strings.CutPrefix(token, "ft_")
	if !ok {
		return "", false
	}
	payloadB64, _, ok := strings.Cut(body, ".")
	if !ok {
		return "", false
	}
	raw, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		return "", false
	}
	var p feedTokenPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return "", false
	}
	if p.Tenant == "" {
		return "", false
	}
	return engine.TenantID(p.Tenant), true
}

// WithFeedTokens enables the minting endpoint.
func WithFeedTokens(mint FeedTokenMinter) V1Option {
	return func(e *endpoints) { e.mintFeedToken = mint }
}

type feedTokenRequest struct {
	Market string `json:"market"`
}

func (e *endpoints) feedTokens(w http.ResponseWriter, r *http.Request) {
	var req feedTokenRequest
	if _, ok := decode(w, r, &req); !ok {
		return
	}
	if req.Market == "" {
		WriteError(w, r, errors.New(errors.CodeInvalidRequest,
			"market is required: a feed token grants exactly one").WithParam("market"))
		return
	}
	info, found, err := e.lookupMarket(tenantOf(r), req.Market)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if !found {
		WriteError(w, r, errors.New(errors.CodeNotFound,
			"no such market: %s", req.Market).WithParam("market"))
		return
	}

	expires := time.Now().Add(FeedTokenTTL)
	token := e.mintFeedToken(tenantOf(r), info.ID, AuthedHash(r), expires)
	WriteJSON(w, http.StatusCreated, struct {
		FeedToken string `json:"feed_token"`
		Market    string `json:"market"`
		ExpiresAt string `json:"expires_at"`
	}{token, info.Symbol, expires.UTC().Format(time.RFC3339)})
}
