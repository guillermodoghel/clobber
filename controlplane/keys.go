package controlplane

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/clobberhq/clobber/controlplane/routing"
	"github.com/clobberhq/clobber/errors"
)

// keys.go implements W6-B4: every admin call that touches a cell's key material or limits goes
// through the control plane (P3), never straight from the dashboard to a cell. The four
// handlers below proxy their matching gateway/admin.go endpoint, and the two that mint or revoke
// a secret key also keep the key index (Store.PutKey / DeleteKeyByID) and the published routing
// table's Keys map in step, so a router can turn a bearer token into a tenant without ever
// dialing a cell's admin listener itself.
//
// DELETE .../publishable_keys/{pk} is deliberately absent: gateway/admin.go has no revoke for a
// publishable key (mintPublishableKey is the only publishable_keys route on the admin surface),
// so there is nothing for this package to proxy.

// tenantCell resolves an environment id to its tenant row and the cell it is pinned to, the
// shared first step of every handler here: not found becomes 404, any other store failure
// becomes 500.
func (s *Server) tenantCell(ctx context.Context, env string) (Tenant, CellRecord, *errors.Error) {
	t, err := s.findTenant(ctx, env)
	if err == ErrNotFound {
		return Tenant{}, CellRecord{}, errors.New(errors.CodeNotFound, "no such environment")
	}
	if err != nil {
		return Tenant{}, CellRecord{}, errors.New(errors.CodeInternal, "listing tenants: %v", err)
	}
	cell, err := s.store.Cell(ctx, t.Cell)
	if err != nil {
		return Tenant{}, CellRecord{}, errors.New(errors.CodeInternal, "reading cell %s: %v", t.Cell, err)
	}
	return t, cell, nil
}

// cellRequest sends one admin API call to cell's AdminURL and returns the raw status and body,
// so callers can either decode a success body (mint) or forward an error verbatim (every
// handler here, on whatever status the cell answered with) without this package re-encoding it
// in its own error shape.
func (s *Server) cellRequest(ctx context.Context, cell CellRecord, method, path string, body []byte) (int, []byte, *errors.Error) {
	token, err := s.resolveToken(cell.AdminTokenRef)
	if err != nil {
		return 0, nil, errors.New(errors.CodeInternal,
			"resolving admin token for cell %s: %v", cell.Cell.ID, err)
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(cell.AdminURL, "/")+path, reader)
	if err != nil {
		return 0, nil, errors.New(errors.CodeInternal, "building admin request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := adminHTTPClient.Do(req)
	if err != nil {
		return 0, nil, errors.New(errors.CodeInternal, "calling cell %s: %v", cell.Cell.ID, err)
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, nil, errors.New(errors.CodeInternal, "reading cell %s response: %v", cell.Cell.ID, err)
	}
	return resp.StatusCode, respBody, nil
}

// forwardJSON writes the cell's own status and body straight through: this is what "answers the
// cell's response verbatim" and "errors from the cell pass through with their status and body"
// both mean in practice, for both the happy path and every error shape the cell's own error
// catalog produces.
func forwardJSON(w http.ResponseWriter, status int, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(body)
}

// publishKeys re-projects the store's full key index into the routing table's Keys map and
// bumps the version, the same "rebuild the whole projection" pattern placement.go's
// publishTenants uses.
func (s *Server) publishKeys(ctx context.Context) (routing.Signed, error) {
	keys, err := s.store.Keys(ctx)
	if err != nil {
		return routing.Signed{}, err
	}
	return s.Publish(ctx, func(prev routing.Table) routing.Table {
		next := prev
		next.Keys = keys
		return next
	})
}

// publishPublishableKeys is publishKeys's twin for Table.PublishableKeys.
func (s *Server) publishPublishableKeys(ctx context.Context) (routing.Signed, error) {
	pks, err := s.store.PublishableKeys(ctx)
	if err != nil {
		return routing.Signed{}, err
	}
	return s.Publish(ctx, func(prev routing.Table) routing.Table {
		next := prev
		next.PublishableKeys = pks
		return next
	})
}

// mintKeyRequest is the wire shape of POST .../keys, identical to gateway/admin.go's mintKey
// body: role required, kind defaults to test.
type mintKeyRequest struct {
	Role string `json:"role"`
	Kind string `json:"kind"`
}

// postKey implements POST /cp/v1/environments/{env}/keys: proxy the mint to the tenant's cell,
// index sha256(plaintext) -> tenant with the key id (never the plaintext itself), bump the
// routing version, answer the cell's response verbatim. On a store write or publish failure
// after the cell has already minted the key, this deletes nothing on the cell: the card is
// explicit that key mint has no orphan-cleanup path, unlike placement's tenant create.
func (s *Server) postKey(w http.ResponseWriter, r *http.Request) {
	env := chi.URLParam(r, "env")
	ctx := r.Context()

	var req mintKeyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, r, errors.New(errors.CodeInvalidRequest, "malformed JSON body"))
		return
	}

	t, cell, cerr := s.tenantCell(ctx, env)
	if cerr != nil {
		writeError(w, r, cerr)
		return
	}

	body, err := json.Marshal(req)
	if err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "encoding mint-key request: %v", err))
		return
	}
	status, respBody, cerr := s.cellRequest(ctx, cell, http.MethodPost,
		"/admin/v1/tenants/"+url.PathEscape(env)+"/keys", body)
	if cerr != nil {
		writeError(w, r, cerr)
		return
	}
	if status != http.StatusCreated {
		forwardJSON(w, status, respBody)
		return
	}

	var parsed struct {
		Tenant string      `json:"tenant"`
		Key    adminKeyDTO `json:"key"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "decoding mint-key response: %v", err))
		return
	}

	hash := sha256.Sum256([]byte(parsed.Key.Secret))
	if err := s.store.PutKey(ctx, hash, parsed.Key.ID, t.ID); err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "storing key index: %v", err))
		return
	}
	if _, err := s.publishKeys(ctx); err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "publishing routing table: %v", err))
		return
	}

	forwardJSON(w, status, respBody)
}

// deleteKey implements DELETE /cp/v1/environments/{env}/keys/{id}: proxy the revoke to the
// tenant's cell, drop the hash from the key index by id, bump the routing version, answer the
// cell's response verbatim. A key already gone from the index (drift, or a second revoke racing
// this one) is not treated as this request's failure: the cell is the source of truth for
// whether the key still works, and it already answered.
func (s *Server) deleteKey(w http.ResponseWriter, r *http.Request) {
	env := chi.URLParam(r, "env")
	keyID := chi.URLParam(r, "id")
	ctx := r.Context()

	_, cell, cerr := s.tenantCell(ctx, env)
	if cerr != nil {
		writeError(w, r, cerr)
		return
	}

	status, respBody, cerr := s.cellRequest(ctx, cell, http.MethodDelete,
		"/admin/v1/tenants/"+url.PathEscape(env)+"/keys/"+url.PathEscape(keyID), nil)
	if cerr != nil {
		writeError(w, r, cerr)
		return
	}
	if status != http.StatusOK {
		forwardJSON(w, status, respBody)
		return
	}

	if _, err := s.store.DeleteKeyByID(ctx, keyID); err != nil && err != ErrNotFound {
		writeError(w, r, errors.New(errors.CodeInternal, "removing key from index: %v", err))
		return
	}
	if _, err := s.publishKeys(ctx); err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "publishing routing table: %v", err))
		return
	}

	forwardJSON(w, status, respBody)
}

// mintPublishableKeyRequest is the wire shape of POST .../publishable_keys, identical to
// gateway/admin.go's mintPublishableKey body.
type mintPublishableKeyRequest struct {
	Kind string `json:"kind"`
}

// postPublishableKey implements POST /cp/v1/environments/{env}/publishable_keys: proxy the mint,
// index the pk_ string itself (not secret, so no hashing) to the tenant, bump the routing
// version, answer the cell's response verbatim.
func (s *Server) postPublishableKey(w http.ResponseWriter, r *http.Request) {
	env := chi.URLParam(r, "env")
	ctx := r.Context()

	var req mintPublishableKeyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, r, errors.New(errors.CodeInvalidRequest, "malformed JSON body"))
		return
	}

	t, cell, cerr := s.tenantCell(ctx, env)
	if cerr != nil {
		writeError(w, r, cerr)
		return
	}

	body, err := json.Marshal(req)
	if err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "encoding mint-publishable-key request: %v", err))
		return
	}
	status, respBody, cerr := s.cellRequest(ctx, cell, http.MethodPost,
		"/admin/v1/tenants/"+url.PathEscape(env)+"/publishable_keys", body)
	if cerr != nil {
		writeError(w, r, cerr)
		return
	}
	if status != http.StatusCreated {
		forwardJSON(w, status, respBody)
		return
	}

	var parsed struct {
		Tenant string      `json:"tenant"`
		Key    adminKeyDTO `json:"key"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "decoding mint-publishable-key response: %v", err))
		return
	}

	if err := s.store.PutPublishableKey(ctx, parsed.Key.Secret, t.ID); err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "storing publishable key index: %v", err))
		return
	}
	if _, err := s.publishPublishableKeys(ctx); err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "publishing routing table: %v", err))
		return
	}

	forwardJSON(w, status, respBody)
}

// adoptPublishableKeyRequest carries the pk_ string an operator already holds.
type adoptPublishableKeyRequest struct {
	Key string `json:"key"`
}

// adoptPublishableKeyResponse says what happened, so a script can tell an adoption from a no-op.
type adoptPublishableKeyResponse struct {
	EnvID   string `json:"env_id"`
	Key     string `json:"key"`
	Adopted bool   `json:"adopted"`
}

// postAdoptPublishableKey implements POST /cp/v1/environments/{env}/publishable_keys/adopt: take
// a pk_ string that already exists on the cell and put it in the routing table.
//
// This is the repair path for every pk_ minted before the control plane existed, or minted
// straight against a cell's admin API (env_demo's and env_solada's were, which is why the feed
// answered 4001 to keys that were perfectly valid on the cell: the router validates a pk_ only
// against the routing table, and the table is only ever written by the mint that goes through
// here).
//
// Why the key has to be supplied rather than read off the cell, which is what CLO-119 assumed:
// a publishable key is stored the same way an API key is, as a sha256 hash of its string
// (gateway.HashKey), and the plaintext exists nowhere on a running cell. A hash cannot be turned
// back into the key the router has to match on. So the string comes from whoever kept it (the
// dashboard stores it at environment creation, since a publishable key is made to be published)
// and this handler proves it before believing it: the same hash the cell would compute has to
// appear in that tenant's key list on that cell. An invented or mistyped key fails the check and
// nothing is written.
func (s *Server) postAdoptPublishableKey(w http.ResponseWriter, r *http.Request) {
	env := chi.URLParam(r, "env")
	ctx := r.Context()

	var req adoptPublishableKeyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, r, errors.New(errors.CodeInvalidRequest, "malformed JSON body"))
		return
	}
	if !strings.HasPrefix(req.Key, "pk_test_") && !strings.HasPrefix(req.Key, "pk_live_") {
		writeError(w, r, errors.New(errors.CodeInvalidRequest,
			"key must be a publishable key (pk_test_ or pk_live_)").WithParam("key"))
		return
	}

	t, cell, cerr := s.tenantCell(ctx, env)
	if cerr != nil {
		writeError(w, r, cerr)
		return
	}

	// sha256 of the key string: the definition lives in gateway.HashKey, and it is repeated
	// here rather than imported for the same reason reconcile.go decodes the cell's hex hashes
	// itself, to keep the control plane off the gateway package in production code.
	want := hex.EncodeToString(hashOfKeyString(req.Key))

	keys, cerr := s.cellListKeys(ctx, cell, string(t.ID))
	if cerr != nil {
		writeError(w, r, cerr)
		return
	}
	found := false
	for _, k := range keys {
		if strings.EqualFold(k.Hash, want) {
			found = true
			break
		}
	}
	if !found {
		writeError(w, r, errors.New(errors.CodeNotFound,
			"cell %s holds no key for %s with that hash: the key was never minted here, or it "+
				"belongs to another environment", cell.Cell.ID, env).WithParam("key"))
		return
	}

	if err := s.store.PutPublishableKey(ctx, req.Key, t.ID); err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "storing publishable key index: %v", err))
		return
	}
	if _, err := s.publishPublishableKeys(ctx); err != nil {
		writeError(w, r, errors.New(errors.CodeInternal, "publishing routing table: %v", err))
		return
	}
	writeJSON(w, http.StatusOK, adoptPublishableKeyResponse{EnvID: env, Key: req.Key, Adopted: true})
}

// hashOfKeyString mirrors gateway.HashKey: sha256 over the key string, nothing else.
func hashOfKeyString(key string) []byte {
	sum := sha256.Sum256([]byte(key))
	return sum[:]
}

// putLimits implements PUT /cp/v1/environments/{env}/limits: a plain proxy, body and response
// both verbatim, no store write (limits are not part of the routing table).
func (s *Server) putLimits(w http.ResponseWriter, r *http.Request) {
	env := chi.URLParam(r, "env")
	ctx := r.Context()

	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, r, errors.New(errors.CodeInvalidRequest, "reading request body: %v", err))
		return
	}

	_, cell, cerr := s.tenantCell(ctx, env)
	if cerr != nil {
		writeError(w, r, cerr)
		return
	}

	status, respBody, cerr := s.cellRequest(ctx, cell, http.MethodPut,
		"/admin/v1/tenants/"+url.PathEscape(env)+"/limits", body)
	if cerr != nil {
		writeError(w, r, cerr)
		return
	}
	forwardJSON(w, status, respBody)
}
