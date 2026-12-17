package gateway

import (
	"context"

	"github.com/clobberhq/clobber/engine"
)

// Publishable keys, the browser-safe credential the contract's authentication section describes:
// pk_test_/pk_live_, identifies an environment to the WebSocket feed, grants public channels
// only, safe to ship in front-end code.
//
// A pk_ is minted through the SAME journaled path as an API key: a CreateAPIKey command carrying
// the hash, replayed on restart, migrated with the tenant, revocable with RevokeAPIKey. What
// makes it structurally weaker is enforced by shape at both edges, not by a role:
//
//   - REST refuses it before hashing: validKeyShape admits only ck_ prefixes, so a pk_ in an
//     Authorization header answers the same 401 as garbage, whatever the key view holds.
//   - The feed recognises the pk_ prefix on the auth frame and builds a credential with no
//     account, so a private-channel subscribe answers 4003 by construction (feed/credential.go).
//
// The journaled role is read_only, the weakest that exists, as defence in depth for a code path
// that forgets to check the shape. No engine change: the engine stores a hash and a role and has
// never cared what the secret looked like.

// NewPublishableKeyString mints a fresh publishable key string. Same entropy and alphabet as an
// API key; only the prefix differs, and the prefix is the entire point.
func NewPublishableKeyString(live bool) string {
	prefix := "pk_test_"
	if live {
		prefix = "pk_live_"
	}
	return prefix + keyEntropy()
}

// MintPublishableKey mints the environment's publishable key through the normal command path.
// The dashboard calls this at environment creation and stores the plaintext, which is fine: a
// publishable key is made to be published.
func (c *Gateway) MintPublishableKey(ctx context.Context, tenant engine.TenantID, live bool) (KeyMaterial, error) {
	k := KeyMaterial{
		ID:     engine.KeyID(newID("key")),
		Secret: NewPublishableKeyString(live),
		Role:   RoleReadOnly,
		Live:   live,
	}
	_, err := c.Submit(ctx, engine.Command{
		Tenant: tenant,
		Body: engine.CreateAPIKey{
			Key:  k.ID,
			Hash: HashKey(k.Secret),
			Role: engine.KeyRoleReadOnly,
			Live: live,
		},
	})
	if err != nil {
		return KeyMaterial{}, err
	}
	return k, nil
}
