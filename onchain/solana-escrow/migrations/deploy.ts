// Anchor deploy migration. Runs after `anchor deploy` / `anchor migrate`.
// Deploy targets devnet only for this reference build; mainnet is gated (see
// docs/solada-v2-build-spec.md). Initialization of a per-tenant escrow (pinning
// the cell key) is done by the operator through the Go client, not here.

const anchor = require("@coral-xyz/anchor");

module.exports = async function (provider: anchor.AnchorProvider) {
  anchor.setProvider(provider);
  // Nothing to migrate: escrows are created per tenant via
  // solada_escrow.initialize(cell_pubkey, chain_tag) from the Go client.
};
