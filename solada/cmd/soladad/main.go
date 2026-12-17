// Command soladad is the Solada corridor daemon: it watches two chains for
// deposits, credits them into a Clobber environment, crosses them in one pair
// market, and pays the proceeds out on the other chain. One process, one JSON
// state file, no database, small enough to idle on a 1 GiB box.
//
// Chain adapters are wired here by construction and nowhere else. The
// orchestrator only ever sees the interfaces in solada/adapter.go, so the real
// Solana and Cardano adapters attach at this seam without the packages below
// learning that they exist.
//
// # Operating it
//
// Two facts the deployment depends on, both of them consequences of running on
// a 1 GiB box:
//
// Payouts are serialised daemon wide. The orchestrator holds a semaphore of one
// around every executor Send, across both chains and regardless of withdrawal
// id, because the Cardano executor pays by spawning a Node sidecar whose CML
// wasm module peaks around 217 MiB of RSS per invocation (the sidecar's own
// README records about 220 MiB on a laptop; see
// solada/cardanosign/sidecar/README.md). One at a time fits; two do not, and an
// OOM in the middle of a payout is the one crash whose recovery costs a
// metadata search. The sidecar is spawned per payout and exits, by design, so
// nothing of it is resident between swaps.
//
// "npm ci" inside solada/cardanosign/sidecar is a deploy prerequisite, once per
// deploy, on the box. The Cardano executor has no fallback path: without
// node_modules the sidecar cannot load its signing library and every ADA payout
// fails at the "load" phase. Nothing in Go checks this at startup beyond the
// script's existence, so it belongs in the deploy runbook next to the systemd
// unit, before the first swap.
package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	cardanoescrow "github.com/clobberhq/clobber/onchain/cardano-escrow/client"
	solanaescrow "github.com/clobberhq/clobber/onchain/solana-escrow/client"
	"github.com/clobberhq/clobber/solada"
	"github.com/clobberhq/clobber/solada/attest"
	"github.com/clobberhq/clobber/solada/cardano"
	"github.com/clobberhq/clobber/solada/cardanosign"
	"github.com/clobberhq/clobber/solada/clobber"
	"github.com/clobberhq/clobber/solada/escrow"
	"github.com/clobberhq/clobber/solada/fake"
	"github.com/clobberhq/clobber/solada/monitor"
	"github.com/clobberhq/clobber/solada/solana"
	"github.com/clobberhq/clobber/solada/swap"
	solanago "github.com/gagliardetto/solana-go"
)

// config is everything the daemon reads before it starts. Every field comes
// from a flag, and every flag falls back to an environment variable, because
// the deployment is a systemd unit with an environment file and the keys must
// never sit in a command line.
type config struct {
	listen    string
	statePath string

	clobberURL string
	adminKey   string
	tradingKey string
	market     string

	solana  chainConfig
	cardano chainConfig

	// The knobs the real adapters need. They are read only when the matching
	// chain selects that adapter, and every one an operator must set is
	// checked at startup, by flag name, rather than at the first swap.
	sol solanaConfig
	ada cardanoConfig

	poll              time.Duration
	swapTTL           time.Duration
	lateDepositGrace  time.Duration
	terminalRetention time.Duration
	sweepDeposits     bool
	quoteTTL          time.Duration
	slippageBps       int64
	orderMode         string
	refUSDT           string
	accountPrefix     string
	generation        string
	logLevel          string

	maxOpenSwaps        int
	maxOpenSwapsPerIP   int
	maxSwapsPerIPWindow int
	creationWindow      time.Duration
	trustedClientIPHdr  string
	floorMarginBps      int64
	payoutRetryGrace    time.Duration

	// v2 non-custodial settlement (P6). payoutMode picks the rung of the custody
	// ladder: custodial (v0, the default raw transfer), escrow (v2), or multisig
	// (v1, a documented seam that swap.New refuses until it is built). The rest is
	// read only in escrow mode: the cell signer endpoint and how long an
	// attestation stays valid, and the cell public key the fake escrow verifies
	// against while the real P3/P4 escrow clients are not yet wired.
	payoutMode       string
	solPayoutMode    string
	adaPayoutMode    string
	attestationURL   string
	attestationToken string
	attestationTTL   time.Duration
	cellPubkey       string
	// tenant is the Clobber tenant the cell signer scopes its fill confirmation
	// to, sent on every attestation request. Required in escrow mode, unused
	// otherwise.
	tenant string

	// v2 escrow CLIENTS: what the real Solana (P3) and Cardano (P4) escrow
	// clients need to construct, read only when a real chain adapter runs in
	// escrow payout mode. The RPC, operator keys, Blockfrost and sidecar are the
	// same ones the raw adapters already carry; only the escrow's own identity
	// (its program / script and state token) is new here.
	solEscrowProgramID string
	solEscrowPayer     string
	solEscrowAuthority string

	adaEscrowScriptAddress   string
	adaEscrowSpendScriptCBOR string
	adaEscrowStatePolicyID   string
	adaEscrowStateNameHex    string
	adaEscrowCellVKHex       string
	adaEscrowMintScriptCBOR  string
	adaEscrowGenesisTxHash   string
	adaEscrowGenesisIndex    int
	// The escrow client drives its OWN Node sidecar (onchain/cardano-escrow),
	// not cardanosign's, so it needs its own script path; the network it targets
	// is preprod like the rest of the corridor unless overridden.
	adaEscrowNetwork string
	adaEscrowSidecar string

	// The liquidity monitor: which accounts count as inventory, how often the
	// chains and the ledger are actually read, and where the readings go. An
	// empty licence key means the monitor still serves /metrics and starts
	// nothing.
	mmAccounts     string
	collectEvery   time.Duration
	newrelicKey    string
	newrelicRegion string
	tags           string
}

// chainConfig is one edge: which adapter implementation to build, the Clobber
// currency the chain's asset is credited as, and the policy numbers the page
// shows.
// The three amounts are decimal strings, not minor units, and parsed at the
// chain's own scale (solada.ScaleSOL, solada.ScaleADA) when the daemon starts.
// A configuration that named minor units would silently mean something else the
// day a currency's scale changed, which is exactly what happened to this
// corridor once already.
type chainConfig struct {
	adapter       string
	currency      string
	confirmations int
	explorer      string
	min           string
	max           string
	minPayout     string
}

// solanaConfig is what solada/solana needs: an endpoint, a keystore for the
// per-swap deposit keys, and the vault key plus a state directory for payouts.
// The two directories and the key file hold the only copies of things that
// cannot be regenerated, so they belong on the box's disk, not in a tmpfs.
type solanaConfig struct {
	rpcURL      string
	httpTimeout time.Duration
	keystoreDir string
	stateDir    string
	vaultKey    string
	// vaultAddress is the same vault, named by its public address, for the
	// monitor. It is configured separately on purpose: watching a balance needs
	// no key, and a monitor that derived the address from the keypair would be
	// opening a key file to draw a graph.
	vaultAddress string
}

// cardanoConfig covers both Cardano packages: solada/cardano watches through
// Blockfrost, solada/cardanosign mints addresses and pays through the Node
// sidecar. They share the Blockfrost credentials and the depth policy, because
// they are the same corridor and a watcher that credits at one depth while an
// executor calls final at another is two policies pretending to be one.
type cardanoConfig struct {
	blockfrostKey string
	blockfrostURL string
	network       string
	depth         int64
	keystoreDir   string
	stateDir      string
	vaultKey      string
	vaultMnemonic string
	// vaultAddress is the vault by address, for the monitor, and never derived
	// from the key material next to it.
	vaultAddress  string
	sidecarScript string
	nodeBin       string
	sidecarTO     time.Duration
	recoveryGrace time.Duration
	metadataLabel string
}

func main() {
	cfg, err := parseFlags(os.Args[1:], os.Getenv)
	if err != nil {
		fmt.Fprintf(os.Stderr, "soladad: %v\n", err)
		os.Exit(2)
	}
	if err := run(cfg); err != nil {
		fmt.Fprintf(os.Stderr, "soladad: %v\n", err)
		os.Exit(1)
	}
}

func parseFlags(args []string, getenv func(string) string) (config, error) {
	var cfg config
	fs := flag.NewFlagSet("soladad", flag.ContinueOnError)
	fs.StringVar(&cfg.listen, "listen", envOr(getenv, "SOLADA_LISTEN", "127.0.0.1:8081"),
		"address to serve the swap API on; keep it on localhost behind the dashboard's proxy")
	fs.StringVar(&cfg.statePath, "state", envOr(getenv, "SOLADA_STATE", "soladad-state.json"),
		"path of the JSON state file, written by atomic rename")
	fs.StringVar(&cfg.clobberURL, "clobber-url", envOr(getenv, "SOLADA_CLOBBER_URL", "http://127.0.0.1:8080"),
		"base URL of the clobberd cell serving the demo tenant")
	fs.StringVar(&cfg.adminKey, "clobber-admin-key", getenv("SOLADA_CLOBBER_ADMIN_KEY"),
		"admin API key: accounts and credits. Prefer the environment file over a flag")
	fs.StringVar(&cfg.tradingKey, "clobber-trading-key", getenv("SOLADA_CLOBBER_TRADING_KEY"),
		"trading API key: orders and book reads. Defaults to the admin key")
	fs.StringVar(&cfg.market, "market", envOr(getenv, "SOLADA_MARKET", "SOL-ADA"),
		"the pair market the corridor crosses through")
	fs.StringVar(&cfg.accountPrefix, "account-prefix", envOr(getenv, "SOLADA_ACCOUNT_PREFIX", "solada"),
		"account mapping: each swap trades from its own Clobber account, referenced <prefix>-<swap_id>")

	fs.StringVar(&cfg.solana.adapter, "chain-solana", envOr(getenv, "SOLADA_CHAIN_SOLANA", "fake"),
		"Solana adapter set: solana (devnet, the real one), fake (in memory) or off")
	fs.StringVar(&cfg.solana.currency, "solana-currency", envOr(getenv, "SOLADA_SOLANA_CURRENCY", "SOL"),
		"Clobber currency code SOL deposits are credited as")
	fs.IntVar(&cfg.solana.confirmations, "solana-confirmations", envInt(getenv, "SOLADA_SOLANA_CONFIRMATIONS", 1),
		"confirmations the page shows for the Solana side; the watcher's own finality policy is what actually gates a deposit")
	fs.StringVar(&cfg.solana.explorer, "solana-explorer",
		envOr(getenv, "SOLADA_SOLANA_EXPLORER", "https://explorer.solana.com/tx/%s?cluster=devnet"),
		"explorer URL template for a Solana transaction, with one %s")
	fs.StringVar(&cfg.solana.min, "solana-min", envOr(getenv, "SOLADA_SOLANA_MIN", "0.01"),
		"smallest SOL deposit the corridor accepts, as a decimal string")
	fs.StringVar(&cfg.solana.max, "solana-max", envOr(getenv, "SOLADA_SOLANA_MAX", "5"),
		"largest SOL deposit the page advertises, as a decimal string")
	fs.StringVar(&cfg.solana.minPayout, "solana-min-payout", envOr(getenv, "SOLADA_SOLANA_MIN_PAYOUT", "0.01"),
		"smallest SOL payout Solana will accept, as a decimal string; above the rent exempt minimum so a destination account that does not exist yet can be funded")

	fs.StringVar(&cfg.cardano.adapter, "chain-cardano", envOr(getenv, "SOLADA_CHAIN_CARDANO", "fake"),
		"Cardano adapter set: cardano (preprod through Blockfrost and the signing sidecar), fake (in memory) or off")
	fs.StringVar(&cfg.cardano.currency, "cardano-currency", envOr(getenv, "SOLADA_CARDANO_CURRENCY", "ADA"),
		"Clobber currency code ADA deposits are credited as")
	// One number, three uses: the watcher credits at this depth, the executor
	// calls a payout final at this depth, and the page shows it as
	// confirmations_needed. Splitting them would be two finality policies
	// pretending to be one.
	fs.Int64Var(&cfg.ada.depth, "cardano-depth", envInt64(getenv, "SOLADA_CARDANO_DEPTH", 15),
		"Cardano finality, in blocks behind the tip: the solvency dial, the executor's final depth, and what the page shows as confirmations_needed")
	fs.StringVar(&cfg.cardano.explorer, "cardano-explorer",
		envOr(getenv, "SOLADA_CARDANO_EXPLORER", "https://preprod.cardanoscan.io/transaction/%s"),
		"explorer URL template for a Cardano transaction, with one %s")
	fs.StringVar(&cfg.cardano.min, "cardano-min", envOr(getenv, "SOLADA_CARDANO_MIN", "5"),
		"smallest ADA deposit the corridor accepts, as a decimal string")
	fs.StringVar(&cfg.cardano.max, "cardano-max", envOr(getenv, "SOLADA_CARDANO_MAX", "2000"),
		"largest ADA deposit the page advertises, as a decimal string")
	fs.StringVar(&cfg.cardano.minPayout, "cardano-min-payout", envOr(getenv, "SOLADA_CARDANO_MIN_PAYOUT", "2"),
		"smallest ADA payout Cardano will accept, as a decimal string; above the protocol's minimum output")

	// The real Solana adapter set. The keystore and the state directory hold
	// the only copies of keys and signed transactions, so they live on disk and
	// have no defaults worth guessing.
	fs.StringVar(&cfg.sol.rpcURL, "solana-rpc-url", envOr(getenv, "SOLADA_SOLANA_RPC_URL", solana.DefaultRPCURL),
		"Solana JSON-RPC endpoint; every read is at finalized commitment")
	fs.DurationVar(&cfg.sol.httpTimeout, "solana-http-timeout",
		envDuration(getenv, "SOLADA_SOLANA_HTTP_TIMEOUT", solana.DefaultHTTPTimeout),
		"bound on one Solana JSON-RPC call")
	fs.StringVar(&cfg.sol.keystoreDir, "solana-keystore", getenv("SOLADA_SOLANA_KEYSTORE"),
		"directory for the per-swap Solana deposit keys, one file per swap; v1 does not sweep, so losing it loses the deposits. Required with -chain-solana solana")
	fs.StringVar(&cfg.sol.stateDir, "solana-state", getenv("SOLADA_SOLANA_STATE"),
		"directory for the Solana payout records, one file per withdrawal id; it is what makes a rebroadcast the same transaction. Required with -chain-solana solana")
	fs.StringVar(&cfg.sol.vaultKey, "solana-vault-key", getenv("SOLADA_SOLANA_VAULT_KEY"),
		"file holding the Solana vault keypair (solana-keygen JSON or base58), the account payouts are funded from. Required with -chain-solana solana")
	fs.StringVar(&cfg.sol.vaultAddress, "solana-vault-address", getenv("SOLADA_SOLANA_VAULT_ADDRESS"),
		"the Solana vault's public address, watched by the liquidity monitor. Empty means no vault_onchain and no por_margin for SOL; it is an address and not a key on purpose")

	// The real Cardano adapter set: solada/cardano watches, solada/cardanosign
	// mints addresses and pays through the Node sidecar.
	fs.StringVar(&cfg.ada.blockfrostKey, "blockfrost-key", getenv("SOLADA_BLOCKFROST_KEY"),
		"Blockfrost project key for the Cardano network below. Required with -chain-cardano cardano, and it belongs in the environment file, never in a command line")
	fs.StringVar(&cfg.ada.blockfrostURL, "blockfrost-url", getenv("SOLADA_BLOCKFROST_URL"),
		"override the Blockfrost base URL; empty means the network's own default")
	fs.StringVar(&cfg.ada.network, "cardano-network", envOr(getenv, "SOLADA_CARDANO_NETWORK", string(cardanosign.NetworkPreprod)),
		"preprod, preview or mainnet; it decides the address prefix, so a wrong value fails loudly rather than deriving addresses on the wrong chain")
	fs.StringVar(&cfg.ada.keystoreDir, "cardano-keystore", getenv("SOLADA_CARDANO_KEYSTORE"),
		"directory for the per-swap Cardano deposit keys. Required with -chain-cardano cardano")
	fs.StringVar(&cfg.ada.stateDir, "cardano-state", getenv("SOLADA_CARDANO_STATE"),
		"directory for the Cardano payout intent records, written before the sidecar runs. Required with -chain-cardano cardano")
	fs.StringVar(&cfg.ada.vaultKey, "cardano-vault-key", getenv("SOLADA_CARDANO_VAULT_KEY"),
		"file holding the Cardano vault key as a CIP-5 ed25519_sk bech32 string. Exactly one of this and -cardano-vault-mnemonic is required with -chain-cardano cardano")
	fs.StringVar(&cfg.ada.vaultMnemonic, "cardano-vault-mnemonic", getenv("SOLADA_CARDANO_VAULT_MNEMONIC"),
		"file holding the Cardano vault BIP-39 mnemonic, the other way to name the same vault")
	fs.StringVar(&cfg.ada.vaultAddress, "cardano-vault-address", getenv("SOLADA_CARDANO_VAULT_ADDRESS"),
		"the Cardano vault's bech32 address, watched by the liquidity monitor. Empty means no vault_onchain and no por_margin for ADA; it is an address and not a key on purpose")
	fs.StringVar(&cfg.ada.sidecarScript, "cardano-sidecar", getenv("SOLADA_CARDANO_SIDECAR"),
		"path to solada/cardanosign/sidecar/index.js, the per-payout signer. Run npm ci in that directory once per deploy. Required with -chain-cardano cardano")
	fs.StringVar(&cfg.ada.nodeBin, "cardano-node-bin", envOr(getenv, "SOLADA_CARDANO_NODE_BIN", "node"),
		"the Node interpreter that runs the sidecar")
	fs.DurationVar(&cfg.ada.sidecarTO, "cardano-sidecar-timeout",
		envDuration(getenv, "SOLADA_CARDANO_SIDECAR_TIMEOUT", cardanosign.DefaultSidecarTimeout),
		"bound on one sidecar invocation")
	fs.DurationVar(&cfg.ada.recoveryGrace, "cardano-recovery-grace",
		envDuration(getenv, "SOLADA_CARDANO_RECOVERY_GRACE", cardanosign.DefaultRecoveryGrace),
		"how long an unresolved Cardano payout is left alone before a fresh send is allowed, because a transaction can sit in a mempool the metadata index cannot see")
	fs.StringVar(&cfg.ada.metadataLabel, "cardano-metadata-label",
		envOr(getenv, "SOLADA_CARDANO_METADATA_LABEL", cardanosign.DefaultMetadataLabel),
		"metadata label the withdrawal id is stamped under; it is how a lost payout is recovered from the chain, so it has to stay ours alone")

	fs.DurationVar(&cfg.poll, "poll", envDuration(getenv, "SOLADA_POLL", 10*time.Second),
		"how often the daemon polls the chains and advances swaps; Blockfrost's free tier wants at least 10s")
	fs.DurationVar(&cfg.swapTTL, "swap-ttl", envDuration(getenv, "SOLADA_SWAP_TTL", 30*time.Minute),
		"how long a quote holds a deposit address open")
	fs.DurationVar(&cfg.lateDepositGrace, "late-deposit-grace", envDuration(getenv, "SOLADA_LATE_DEPOSIT_GRACE", time.Hour),
		"how long an expired swap's address stays watched, so a late deposit is honoured rather than stranded")
	fs.DurationVar(&cfg.terminalRetention, "terminal-retention", envDuration(getenv, "SOLADA_TERMINAL_RETENTION", 48*time.Hour),
		"how long an ended swap (done, failed or expired) is kept before the retention sweep deletes its deposit key file and its row, bounding disk on a corridor that no longer resets; must stay well above -late-deposit-grace")
	fs.BoolVar(&cfg.sweepDeposits, "sweep-deposits", envBool(getenv, "SOLADA_SWEEP_DEPOSITS", true),
		"recycle credited deposit addresses into the vault so a two-way corridor stops draining one vault; on by default because this is testnet and it exercises the prod-critical sign-once path while sparing the faucets. Needs the chain's vault address (-solana-vault-address / -cardano-vault-address). Off keeps the plain retention behavior")
	fs.DurationVar(&cfg.quoteTTL, "quote-ttl", envDuration(getenv, "SOLADA_QUOTE_TTL", time.Second),
		"how long a book read is cached behind GET /quote")
	fs.Int64Var(&cfg.slippageBps, "slippage-bps", envInt64(getenv, "SOLADA_SLIPPAGE_BPS", 50),
		"how far past the top of book a swap is allowed to execute")
	fs.StringVar(&cfg.orderMode, "order-mode", envOr(getenv, "SOLADA_ORDER_MODE", swap.OrderModeLimitIOC),
		"limit_ioc (the plan's default, the worst rate is bounded by the limit) or market (max_slippage_bps)")
	fs.StringVar(&cfg.refUSDT, "ref-usdt", getenv("SOLADA_REF_USDT"),
		"reference cross rate the page shows next to the book, as a decimal string")
	fs.StringVar(&cfg.generation, "generation", getenv("SOLADA_GENERATION"),
		"demo generation marker: a new value expires whatever was in flight, which is what the daily reset wants")
	fs.IntVar(&cfg.maxOpenSwaps, "max-open-swaps", envInt(getenv, "SOLADA_MAX_OPEN_SWAPS", 50),
		"how many swaps may be in flight at once; POST /swaps is public and each call mints a chain address")
	fs.IntVar(&cfg.maxOpenSwapsPerIP, "max-open-swaps-per-ip", envInt(getenv, "SOLADA_MAX_OPEN_SWAPS_PER_IP", 3),
		"how many swaps one client address may have in flight")
	fs.IntVar(&cfg.maxSwapsPerIPWindow, "max-swaps-per-ip-window", envInt(getenv, "SOLADA_MAX_SWAPS_PER_IP_WINDOW", 10),
		"how many swaps one client address may create inside -creation-window")
	fs.DurationVar(&cfg.creationWindow, "creation-window", envDuration(getenv, "SOLADA_CREATION_WINDOW", time.Hour),
		"the window -max-swaps-per-ip-window counts over")
	fs.StringVar(&cfg.trustedClientIPHdr, "trusted-client-ip-header",
		envOr(getenv, "SOLADA_TRUSTED_CLIENT_IP_HEADER", "CF-Connecting-IP"),
		"the one header the per-IP creation limit reads the client address from, set by the trusted front and never by the client; \"-\" trusts no header and uses the connection address")
	fs.DurationVar(&cfg.payoutRetryGrace, "payout-retry-grace",
		envDuration(getenv, "SOLADA_PAYOUT_RETRY_GRACE", 5*time.Minute),
		"how long a payout whose send did not resolve is left alone before it is sent again; raised to -cardano-recovery-grace when that is longer, because sending under the executor's own grace only burns a sidecar")
	fs.Int64Var(&cfg.floorMarginBps, "payout-floor-margin-bps", envInt64(getenv, "SOLADA_PAYOUT_FLOOR_MARGIN_BPS", 1_000),
		"head room a minimum deposit leaves above the destination chain's payout floor, on top of the fee and the slippage allowance")
	fs.StringVar(&cfg.solPayoutMode, "solana-payout-mode", getenv("SOLADA_SOLANA_PAYOUT_MODE"),
		"override -payout-mode for the Solana edge only (custodial|escrow); empty uses -payout-mode")
	fs.StringVar(&cfg.adaPayoutMode, "cardano-payout-mode", getenv("SOLADA_CARDANO_PAYOUT_MODE"),
		"override -payout-mode for the Cardano edge only (custodial|escrow); empty uses -payout-mode")
	fs.StringVar(&cfg.payoutMode, "payout-mode", envOr(getenv, "SOLADA_PAYOUT_MODE", string(swap.PayoutModeCustodial)),
		"how payouts leave the daemon: custodial (v0, a raw transfer from the vault, the default), escrow (v2 non-custodial, an attestation submitted to the on-chain escrow), or multisig (v1, a documented seam swap.New refuses until it is built)")
	fs.StringVar(&cfg.attestationToken, "attestation-token", getenv("SOLADA_ATTESTATION_TOKEN"),
		"operator bearer token for the cell attestation endpoint on the admin listener; empty falls back to the tenant admin key (all-in-one dev only)")
	fs.StringVar(&cfg.attestationURL, "attestation-url", envOr(getenv, "SOLADA_ATTESTATION_URL", ""),
		"escrow mode only: base URL of clobberd's admin listener that signs attestations (P5), e.g. http://127.0.0.1:8090; empty falls back to -clobber-url. The endpoint and its JSON are reconciled with P5 at merge")
	fs.DurationVar(&cfg.attestationTTL, "attestation-ttl", envDuration(getenv, "SOLADA_ATTESTATION_TTL", 5*time.Minute),
		"escrow mode only: how long an attestation the signer mints stays valid before the escrow must refuse it; must comfortably exceed the time to submit a payout to the chain")
	fs.StringVar(&cfg.cellPubkey, "cell-pubkey", envOr(getenv, "SOLADA_CELL_PUBKEY", ""),
		"escrow mode with the fake chain adapter only: base64 ed25519 public key the in-memory fake escrow verifies attestations against; the real P3/P4 escrow clients carry the escrow's own configured key and ignore this")
	fs.StringVar(&cfg.tenant, "tenant", envOr(getenv, "SOLADA_TENANT", ""),
		"escrow mode only: the Clobber tenant the cell signer scopes its fill confirmation to, sent on every attestation request. Required in escrow mode")
	fs.StringVar(&cfg.solEscrowProgramID, "solana-escrow-program-id", envOr(getenv, "SOLADA_SOLANA_ESCROW_PROGRAM_ID", ""),
		"escrow mode on the real Solana adapter: the deployed escrow program id (base58). The RPC comes from -solana-rpc-url")
	fs.StringVar(&cfg.solEscrowPayer, "solana-escrow-payer", envOr(getenv, "SOLADA_SOLANA_ESCROW_PAYER", ""),
		"escrow mode on the real Solana adapter: file holding the payer keypair (solana-keygen JSON or base58) that pays fees and submits escrow transactions. It authorizes nothing: only the cell attestation releases funds")
	fs.StringVar(&cfg.solEscrowAuthority, "solana-escrow-authority", getenv("SOLADA_SOLANA_ESCROW_AUTHORITY"),
		"the escrow PDA authority the escrow was initialized under (base58 pubkey); empty means the payer, which must match how the escrow was initialized")
	fs.StringVar(&cfg.adaEscrowScriptAddress, "cardano-escrow-script-address", envOr(getenv, "SOLADA_CARDANO_ESCROW_SCRIPT_ADDRESS", ""),
		"escrow mode on the real Cardano adapter: the escrow validator's bech32 script address (addr_test...)")
	fs.StringVar(&cfg.adaEscrowSpendScriptCBOR, "cardano-escrow-spend-script-cbor", envOr(getenv, "SOLADA_CARDANO_ESCROW_SPEND_SCRIPT_CBOR", ""),
		"escrow mode on the real Cardano adapter: the applied escrow spend validator, hex-encoded (aiken build output)")
	fs.StringVar(&cfg.adaEscrowStatePolicyID, "cardano-escrow-state-policy-id", envOr(getenv, "SOLADA_CARDANO_ESCROW_STATE_POLICY_ID", ""),
		"escrow mode on the real Cardano adapter: the escrow state (thread) token policy id, hex")
	fs.StringVar(&cfg.adaEscrowStateNameHex, "cardano-escrow-state-name-hex", envOr(getenv, "SOLADA_CARDANO_ESCROW_STATE_NAME_HEX", ""),
		"escrow mode on the real Cardano adapter: the escrow state token asset name, hex")
	fs.StringVar(&cfg.adaEscrowCellVKHex, "cardano-escrow-cell-vk", envOr(getenv, "SOLADA_CARDANO_ESCROW_CELL_VK", ""),
		"escrow mode on the real Cardano adapter: the cell ed25519 verification key stored in the escrow datum, hex (32 bytes). Needed only for a genesis fund; a payout-only soladad may leave it empty. Fetch it from GET /admin/v1/attestation_key")
	fs.StringVar(&cfg.adaEscrowMintScriptCBOR, "cardano-escrow-mint-script-cbor", envOr(getenv, "SOLADA_CARDANO_ESCROW_MINT_SCRIPT_CBOR", ""),
		"escrow mode on the real Cardano adapter: the applied one-shot state-token minting policy, hex. Only a genesis fund needs it")
	fs.StringVar(&cfg.adaEscrowGenesisTxHash, "cardano-escrow-genesis-txhash", envOr(getenv, "SOLADA_CARDANO_ESCROW_GENESIS_TXHASH", ""),
		"escrow mode on the real Cardano adapter: the tx hash of the output the genesis mint consumes to fire the one-shot policy. Only a genesis fund needs it")
	fs.IntVar(&cfg.adaEscrowGenesisIndex, "cardano-escrow-genesis-index", envInt(getenv, "SOLADA_CARDANO_ESCROW_GENESIS_INDEX", 0),
		"escrow mode on the real Cardano adapter: the output index paired with -cardano-escrow-genesis-txhash")
	fs.StringVar(&cfg.adaEscrowNetwork, "cardano-escrow-network", envOr(getenv, "SOLADA_CARDANO_ESCROW_NETWORK", "preprod"),
		"escrow mode on the real Cardano adapter: the testnet the escrow lives on (preprod|preview), preprod like the rest of the corridor")
	fs.StringVar(&cfg.adaEscrowSidecar, "cardano-escrow-sidecar", envOr(getenv, "SOLADA_CARDANO_ESCROW_SIDECAR", ""),
		"escrow mode on the real Cardano adapter: path to the escrow's own Node sidecar index.js (onchain/cardano-escrow/client/sidecar, its own npm ci), not cardanosign's")
	fs.StringVar(&cfg.mmAccounts, "mm-accounts", envOr(getenv, "SOLADA_MM_ACCOUNTS", "solada-mm"),
		"comma separated Clobber account references that hold the corridor's own inventory; the monitor reports them as mm_inventory and counts them in ledger_total")
	fs.DurationVar(&cfg.collectEvery, "monitor-collect-every",
		envDuration(getenv, "SOLADA_MONITOR_COLLECT_EVERY", monitor.DefaultCollectEvery),
		"how often the monitor actually reads the chains and the ledger; pushes between collections repeat the last reading")
	fs.StringVar(&cfg.newrelicKey, "newrelic-license-key", getenv("SOLADA_NEWRELIC_LICENSE_KEY"),
		"New Relic ingest licence key to push the corridor's metrics with. Empty means off: no goroutine, no request, and /metrics still carries every number. Prefer the environment file over a flag")
	fs.StringVar(&cfg.newrelicRegion, "newrelic-region", getenv("SOLADA_NEWRELIC_REGION"),
		"New Relic data centre the metrics go to: eu, or empty for the US one")
	fs.StringVar(&cfg.tags, "tags", getenv("SOLADA_TAGS"),
		"comma separated extra tags on every pushed series, e.g. env:sandbox; corridor:<market> is always there")
	fs.StringVar(&cfg.logLevel, "log-level", envOr(getenv, "SOLADA_LOG_LEVEL", "info"),
		"debug, info, warn or error, optionally with ,console for the human readable encoder; JSON otherwise, which is what Datadog facets")
	if err := fs.Parse(args); err != nil {
		return config{}, err
	}
	if cfg.adminKey == "" {
		return config{}, errors.New("an admin API key is required (-clobber-admin-key or SOLADA_CLOBBER_ADMIN_KEY)")
	}
	if cfg.tradingKey == "" {
		cfg.tradingKey = cfg.adminKey
	}
	if cfg.attestationURL == "" {
		// The cell signer is a clobberd endpoint, so the gateway URL is the honest
		// default; an operator whose admin listener is on a separate port overrides
		// it. Only read in escrow mode.
		cfg.attestationURL = cfg.clobberURL
	}
	// The depth is the confirmation count the page shows: one number, set once.
	cfg.cardano.confirmations = int(cfg.ada.depth)
	return cfg, nil
}

// buildChains is the wiring seam. Adding a real chain means adding a case here
// and nothing else: the orchestrator knows only the adapter interfaces, and the
// chain packages know nothing about the orchestrator, so neither can import the
// other into a cycle.
func buildChains(cfg config) (map[solada.Chain]swap.ChainSet, error) {
	out := map[solada.Chain]swap.ChainSet{}
	type edge struct {
		chain solada.Chain
		conf  chainConfig
		scale uint8
	}
	for _, e := range []edge{
		{solada.ChainSolana, cfg.solana, solada.ScaleSOL},
		{solada.ChainCardano, cfg.cardano, solada.ScaleADA},
	} {
		amounts := map[string]int64{}
		for flag, value := range map[string]string{"min": e.conf.min, "max": e.conf.max, "min-payout": e.conf.minPayout} {
			v, err := clobber.ParseMinor(value, e.scale)
			if err != nil {
				return nil, fmt.Errorf("%s %s: %q is not a decimal amount at scale %d: %w",
					e.chain, flag, value, e.scale, err)
			}
			amounts[flag] = v
		}
		set := swap.ChainSet{
			Chain:          e.chain,
			Currency:       e.conf.currency,
			Scale:          e.scale,
			Confirmations:  e.conf.confirmations,
			ExplorerTx:     e.conf.explorer,
			MinMinor:       amounts["min"],
			MaxMinor:       amounts["max"],
			MinPayoutMinor: amounts["min-payout"],
		}
		switch {
		case e.conf.adapter == "fake":
			f := fake.New(e.chain)
			set.Watcher, set.Executor, set.Addresses = f, f, f
			// The fake chain has no explorer.
			set.ExplorerTx = ""
		case e.conf.adapter == "off":
			continue
		case e.conf.adapter == "solana" && e.chain == solada.ChainSolana:
			if err := buildSolana(cfg, &set); err != nil {
				return nil, err
			}
		case e.conf.adapter == "cardano" && e.chain == solada.ChainCardano:
			if err := buildCardano(cfg, &set); err != nil {
				return nil, err
			}
		case e.conf.adapter == "solana" || e.conf.adapter == "cardano":
			return nil, fmt.Errorf("the %s adapter set does not belong on the %s edge", e.conf.adapter, e.chain)
		default:
			return nil, fmt.Errorf("unknown adapter %q for %s", e.conf.adapter, e.chain)
		}
		// The payout mode and its escrow client are the v2 wiring. Custodial (the
		// default) leaves the escrow unset and behaves exactly as before. A chain
		// may override the corridor-wide mode, so one edge can run escrow while the
		// other stays custodial: today Solana's escrow is deployed and Cardano's is
		// not, so the corridor runs Solana in escrow and Cardano in custodial.
		mode := cfg.payoutMode
		if ov := perChainPayoutMode(cfg, e.chain); ov != "" {
			mode = ov
		}
		set.PayoutMode = swap.PayoutMode(mode)
		esc, err := buildEscrow(cfg, e.chain, e.conf.adapter, swap.PayoutMode(mode))
		if err != nil {
			return nil, err
		}
		set.Escrow = esc
		out[e.chain] = set
	}
	if len(out) == 0 {
		return nil, errors.New("every chain is off, so there is no corridor to run")
	}
	return out, nil
}

// logEscrowWiring says once, at startup, exactly where each escrow leg will look on
// chain. It is a startup line and not a comment because of what happened on
// 2026-08-26: the Solana authority is the ONE escrow key that is optional (see
// buildEscrow, and Config.Authority in the client, which falls back to the payer's
// public key when it is zero), so an absent SOLADA_SOLANA_ESCROW_AUTHORITY starts
// clean, derives the escrow PDA from the PAYER instead of from the admin that
// initialised it, and then fails every payout with AccountNotInitialized 3012
// against an account nobody ever created. That cost an evening. A derivation nobody
// can see is a derivation nobody can check, so it goes in the log, at warn when the
// authority is unset and at info when it is given, with the derived PDA either way.
func logEscrowWiring(log *slog.Logger, cfg config, chains map[solada.Chain]swap.ChainSet) {
	for _, chain := range []solada.Chain{solada.ChainSolana, solada.ChainCardano} {
		set, ok := chains[chain]
		if !ok || set.PayoutMode != swap.PayoutModeEscrow || set.Escrow == nil {
			continue
		}
		level := slog.LevelInfo
		attrs := []any{"chain", string(chain)}
		switch chain {
		case solada.ChainSolana:
			if cfg.solEscrowProgramID == "" {
				break // the fake escrow: nothing is derived, so there is nothing to check
			}
			attrs = append(attrs, "program_id", cfg.solEscrowProgramID)
			if cfg.solEscrowAuthority == "" {
				level = slog.LevelWarn
				attrs = append(attrs, "authority", "unset, so the escrow PDA is derived from the payer")
			} else {
				attrs = append(attrs, "authority", cfg.solEscrowAuthority)
			}
			// The addresses come off the client rather than being re-derived here:
			// the number that matters is the one the client will actually use.
			if a, ok := set.Escrow.(interface {
				EscrowAddress() solanago.PublicKey
			}); ok {
				attrs = append(attrs, "escrow_pda", a.EscrowAddress().String())
			}
			if a, ok := set.Escrow.(interface {
				VaultAddress() solanago.PublicKey
			}); ok {
				attrs = append(attrs, "vault_pda", a.VaultAddress().String())
			}
		case solada.ChainCardano:
			if cfg.adaEscrowScriptAddress == "" {
				break // the fake escrow again
			}
			// Cardano has no PDA to get wrong: the script address, the thread token
			// and the cell key are all given, so this line is the record of which
			// instance is wired, not a warning about a silent default.
			attrs = append(attrs, "script_address", cfg.adaEscrowScriptAddress,
				"state_policy_id", cfg.adaEscrowStatePolicyID)
		}
		log.Log(context.Background(), level, "escrow wiring", attrs...)
	}
}

// buildEscrow wires a chain's v2 non-custodial escrow when -payout-mode is
// escrow. It is the seam the real P3 (Solana) and P4 (Cardano) escrow clients
// attach at: today only the in-memory fake is available, and only for the fake
// chain adapter, so an escrow-mode corridor can run locally against fakes exactly
// as the swap package's tests do. A real chain adapter in escrow mode is refused
// with a clear message until its escrow client lands. custodial and multisig
// leave the escrow unset (multisig is then refused by swap.New).
func buildEscrow(cfg config, chain solada.Chain, adapter string, mode swap.PayoutMode) (escrow.Escrow, error) {
	if mode != swap.PayoutModeEscrow {
		return nil, nil
	}
	wire, err := attestChainWire(chain)
	if err != nil {
		return nil, err
	}
	switch adapter {
	case "fake":
		if cfg.cellPubkey == "" {
			return nil, missing("-cell-pubkey", "SOLADA_CELL_PUBKEY",
				"the ed25519 public key the fake escrow verifies attestations against, required in escrow mode with the fake adapter")
		}
		pub, err := base64.StdEncoding.DecodeString(cfg.cellPubkey)
		if err != nil {
			return nil, fmt.Errorf("-cell-pubkey is not valid base64: %w", err)
		}
		if len(pub) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("-cell-pubkey decodes to %d bytes, want the %d of an ed25519 public key", len(pub), ed25519.PublicKeySize)
		}
		return escrow.NewFake(escrow.Config{Chain: wire, CellPub: ed25519.PublicKey(pub)}), nil
	}

	// A real chain adapter drives its real escrow contract.
	switch chain {
	case solada.ChainSolana:
		if cfg.solEscrowProgramID == "" {
			return nil, missing("-solana-escrow-program-id", "SOLADA_SOLANA_ESCROW_PROGRAM_ID",
				"the deployed Solana escrow program the payout submits attestations to")
		}
		if cfg.solEscrowPayer == "" {
			return nil, missing("-solana-escrow-payer", "SOLADA_SOLANA_ESCROW_PAYER",
				"the keypair that pays for the payout transaction (not the trust anchor; only the cell key the escrow holds authorizes a payout)")
		}
		pid, err := solanago.PublicKeyFromBase58(cfg.solEscrowProgramID)
		if err != nil {
			return nil, fmt.Errorf("-solana-escrow-program-id: %w", err)
		}
		payer, err := solanago.PrivateKeyFromSolanaKeygenFile(cfg.solEscrowPayer)
		if err != nil {
			return nil, fmt.Errorf("-solana-escrow-payer: %w", err)
		}
		escCfg := solanaescrow.Config{RPCURL: cfg.sol.rpcURL, ProgramID: pid, Payer: payer}
		if cfg.solEscrowAuthority != "" {
			auth, err := solanago.PublicKeyFromBase58(cfg.solEscrowAuthority)
			if err != nil {
				return nil, fmt.Errorf("-solana-escrow-authority: %w", err)
			}
			escCfg.Authority = auth
		}
		return solanaescrow.NewClient(escCfg)
	case solada.ChainCardano:
		if cfg.adaEscrowScriptAddress == "" {
			return nil, missing("-cardano-escrow-script-address", "SOLADA_CARDANO_ESCROW_SCRIPT_ADDRESS",
				"the escrow validator's bech32 script address the payout spends from; derive and genesis-fund it first with the escrow-admin tool")
		}
		if cfg.adaEscrowSpendScriptCBOR == "" {
			return nil, missing("-cardano-escrow-spend-script-cbor", "SOLADA_CARDANO_ESCROW_SPEND_SCRIPT_CBOR",
				"the applied escrow spend validator CBOR the payout witnesses the spend with")
		}
		if cfg.adaEscrowStatePolicyID == "" || cfg.adaEscrowStateNameHex == "" {
			return nil, missing("-cardano-escrow-state-policy-id / -cardano-escrow-state-name-hex",
				"SOLADA_CARDANO_ESCROW_STATE_POLICY_ID / SOLADA_CARDANO_ESCROW_STATE_NAME_HEX",
				"the escrow state (thread) token identity that pins the one escrow UTxO")
		}
		if cfg.adaEscrowSidecar == "" {
			return nil, missing("-cardano-escrow-sidecar", "SOLADA_CARDANO_ESCROW_SIDECAR",
				"path to the escrow's own Node sidecar index.js; it is a separate npm ci from cardanosign's")
		}
		ecfg := cardanoescrow.Config{
			Network:         cfg.adaEscrowNetwork,
			ScriptAddress:   cfg.adaEscrowScriptAddress,
			SpendScriptCBOR: cfg.adaEscrowSpendScriptCBOR,
			StatePolicyID:   cfg.adaEscrowStatePolicyID,
			StateNameHex:    cfg.adaEscrowStateNameHex,
			CellVKHex:       cfg.adaEscrowCellVKHex,
			MintScriptCBOR:  cfg.adaEscrowMintScriptCBOR,
			GenesisTxHash:   cfg.adaEscrowGenesisTxHash,
			GenesisIndex:    cfg.adaEscrowGenesisIndex,
			BlockfrostKey:   cfg.ada.blockfrostKey,
			BlockfrostURL:   cfg.ada.blockfrostURL,
			NodeBin:         cfg.ada.nodeBin,
			SidecarScript:   cfg.adaEscrowSidecar,
			SidecarTimeout:  cfg.ada.sidecarTO,
		}
		// The escrow operator signs and pays fees only; the cell attestation, not
		// this key, authorizes any release. It is the same Cardano vault key the
		// raw adapter already holds.
		switch {
		case cfg.ada.vaultKey != "":
			ecfg.OperatorKeyFile = cfg.ada.vaultKey
		case cfg.ada.vaultMnemonic != "":
			ecfg.OperatorMnemonicFile = cfg.ada.vaultMnemonic
		default:
			return nil, missing("-cardano-vault-key", "SOLADA_CARDANO_VAULT_KEY",
				"the Cardano vault key the escrow payout signs fees with (never releases funds on its own)")
		}
		return cardanoescrow.New(ecfg)
	default:
		return nil, fmt.Errorf("no escrow client for chain %s", chain)
	}
}

// escrowModeActive reports whether any edge runs in escrow mode, so the cell
// attestation client is wired whenever at least one chain needs it.
func escrowModeActive(cfg config) bool {
	esc := string(swap.PayoutModeEscrow)
	return cfg.payoutMode == esc || cfg.solPayoutMode == esc || cfg.adaPayoutMode == esc
}

// perChainPayoutMode returns a chain's payout-mode override, or "" to use the
// corridor-wide -payout-mode. It lets one edge run escrow while the other stays
// custodial while the second chain's escrow is not yet deployed.
func perChainPayoutMode(cfg config, chain solada.Chain) string {
	switch chain {
	case solada.ChainSolana:
		return cfg.solPayoutMode
	case solada.ChainCardano:
		return cfg.adaPayoutMode
	default:
		return ""
	}
}

// attestChainWire maps a corridor chain onto the attestation's one-byte wire
// value, the constant an escrow compares against its own chain.
func attestChainWire(c solada.Chain) (attest.Chain, error) {
	switch c {
	case solada.ChainSolana:
		return attest.ChainSolana, nil
	case solada.ChainCardano:
		return attest.ChainCardano, nil
	default:
		return 0, fmt.Errorf("no attestation chain wire value for %s", c)
	}
}

// missing names the flag an operator forgot, at startup, instead of letting the
// first swap of the day discover it. Every required path below goes through it.
func missing(flag, env, what string) error {
	return fmt.Errorf("%s (or %s) is required by this chain adapter: it is %s", flag, env, what)
}

// buildSolana constructs solada/solana: the per-swap keystore, the finalized
// deposit watcher and the sign-once executor, all against one RPC endpoint.
func buildSolana(cfg config, set *swap.ChainSet) error {
	switch {
	case cfg.sol.keystoreDir == "":
		return missing("-solana-keystore", "SOLADA_SOLANA_KEYSTORE",
			"where the per-swap deposit keys are kept, and v1 does not sweep, so it is also the proof of reserves set")
	case cfg.sol.stateDir == "":
		return missing("-solana-state", "SOLADA_SOLANA_STATE",
			"where a signed payout is persisted before it is broadcast, which is what makes a retry the same transaction")
	case cfg.sol.vaultKey == "":
		return missing("-solana-vault-key", "SOLADA_SOLANA_VAULT_KEY",
			"the keypair payouts are funded from")
	}
	addresses, err := solana.NewAddressSource(cfg.sol.keystoreDir)
	if err != nil {
		return fmt.Errorf("solana address source: %w", err)
	}
	watcher, err := solana.NewWatcher(solana.WatcherConfig{
		RPCURL:      cfg.sol.rpcURL,
		HTTPTimeout: cfg.sol.httpTimeout,
	})
	if err != nil {
		return fmt.Errorf("solana watcher: %w", err)
	}
	executor, err := solana.NewExecutor(solana.ExecutorConfig{
		RPCURL:       cfg.sol.rpcURL,
		HTTPTimeout:  cfg.sol.httpTimeout,
		StateDir:     cfg.sol.stateDir,
		VaultKeyPath: cfg.sol.vaultKey,
		// The executor is also the deposit sweeper: it loads a swap's deposit key
		// from the same keystore to drain that address into the vault.
		Keys: addresses,
	})
	if err != nil {
		return fmt.Errorf("solana executor: %w", err)
	}
	// The vault the sweeper recycles deposits into is the one the monitor watches,
	// named by address and not derived from the payout keypair. Empty leaves the
	// chain without a sweep target, so sweeping stays off for it.
	set.VaultAddress = cfg.sol.vaultAddress
	set.Watcher, set.Executor, set.Addresses = watcher, executor, addresses
	return nil
}

// buildCardano constructs both Cardano packages: the Blockfrost watcher from
// solada/cardano, and the keystore plus sidecar executor from
// solada/cardanosign. They share the Blockfrost credentials and the depth.
func buildCardano(cfg config, set *swap.ChainSet) error {
	switch {
	case cfg.ada.blockfrostKey == "":
		return missing("-blockfrost-key", "SOLADA_BLOCKFROST_KEY",
			"the project key every Cardano read and every payout goes through")
	case cfg.ada.keystoreDir == "":
		return missing("-cardano-keystore", "SOLADA_CARDANO_KEYSTORE",
			"where the per-swap deposit keys are kept, and v1 does not sweep, so it is also the proof of reserves set")
	case cfg.ada.stateDir == "":
		return missing("-cardano-state", "SOLADA_CARDANO_STATE",
			"where a payout intent is written before the sidecar runs, which is what keeps one withdrawal id to one payment")
	case cfg.ada.sidecarScript == "":
		return missing("-cardano-sidecar", "SOLADA_CARDANO_SIDECAR",
			"the path to sidecar/index.js, the per-payout signer (npm ci in that directory is a deploy step)")
	case (cfg.ada.vaultKey == "") == (cfg.ada.vaultMnemonic == ""):
		return errors.New("exactly one of -cardano-vault-key and -cardano-vault-mnemonic is required for the cardano adapter: " +
			"the vault is named once, by key file or by mnemonic file, never by both and never by neither")
	}
	network := cardanosign.Network(cfg.ada.network)
	if !network.Valid() {
		return fmt.Errorf("-cardano-network %q is not a Cardano network: preprod, preview or mainnet", cfg.ada.network)
	}

	var clientOpts []cardano.ClientOption
	if cfg.ada.blockfrostURL != "" {
		clientOpts = append(clientOpts, cardano.WithBaseURL(cfg.ada.blockfrostURL))
	}
	client, err := cardano.NewClient(cfg.ada.blockfrostKey, clientOpts...)
	if err != nil {
		return fmt.Errorf("blockfrost client: %w", err)
	}
	// The daemon's own -poll owns the cadence (and refuses to run faster than
	// the free tier tolerates, see run), so the watcher's guard is off: two
	// throttles on one loop only make the slower one a mystery.
	watcher, err := cardano.NewWatcher(client,
		cardano.WithDepth(cfg.ada.depth),
		cardano.WithMinPollInterval(0),
	)
	if err != nil {
		return fmt.Errorf("cardano watcher: %w", err)
	}
	keystore, err := cardanosign.NewKeyStore(cfg.ada.keystoreDir, network)
	if err != nil {
		return fmt.Errorf("cardano keystore: %w", err)
	}
	executor, err := cardanosign.New(cardanosign.Config{
		StateDir:          cfg.ada.stateDir,
		Network:           network,
		BlockfrostKey:     cfg.ada.blockfrostKey,
		BlockfrostURL:     cfg.ada.blockfrostURL,
		VaultKeyFile:      cfg.ada.vaultKey,
		VaultMnemonicFile: cfg.ada.vaultMnemonic,
		NodeBin:           cfg.ada.nodeBin,
		SidecarScript:     cfg.ada.sidecarScript,
		SidecarTimeout:    cfg.ada.sidecarTO,
		MetadataLabel:     cfg.ada.metadataLabel,
		FinalDepth:        cfg.ada.depth,
		RecoveryGrace:     cfg.ada.recoveryGrace,
		// The executor is also the deposit sweeper: it resolves a swap's deposit
		// key and address through the same keystore to drain that address into the
		// vault via the sidecar's sweep mode.
		Keystore: keystore,
	})
	if err != nil {
		return fmt.Errorf("cardano executor: %w", err)
	}
	// The vault the sweeper recycles deposits into is the one the monitor watches,
	// by address, never derived from the payout key material. Empty leaves the
	// chain without a sweep target, so sweeping stays off for it.
	set.VaultAddress = cfg.ada.vaultAddress
	set.Watcher, set.Executor, set.Addresses = watcher, executor, keystore
	return nil
}

// monitorCurrencies is the corridor as the liquidity monitor sees it: one entry
// per configured chain, carrying the Clobber currency's own scale (the ledger's
// units, which the vault reader converts into) and a vault reader when an
// address was configured for that chain.
//
// The readers watch ADDRESSES. No key file is opened to draw a graph, which is
// why the two vault addresses are their own flags rather than something derived
// from the keypairs sitting next to them.
func monitorCurrencies(cfg config, chains map[solada.Chain]swap.ChainSet, market swap.Market) ([]monitor.Currency, error) {
	var out []monitor.Currency
	for _, chain := range []solada.Chain{solada.ChainSolana, solada.ChainCardano} {
		set, ok := chains[chain]
		if !ok {
			continue
		}
		scale := market.SettlementScale
		if set.Currency == market.BaseCurrency {
			scale = market.BaseScale
		}
		vault, err := vaultReader(cfg, chain, set.Scale, scale)
		if err != nil {
			return nil, err
		}
		out = append(out, monitor.Currency{
			Code:   set.Currency,
			Chain:  chain,
			Scale:  scale,
			Vault:  vault,
			Escrow: escrowReader(set, scale),
		})
	}
	return out, nil
}

// vaultReader builds one chain's balance read, or nil when the corridor is not
// on that chain for real (a fake edge has no vault) or no address was
// configured. It builds its own read-only client rather than borrowing the
// watcher the orchestrator polls with: the clients are a struct and an
// http.Client each, and a monitor that shared the poll loop's client would
// share its cursor bookkeeping too.
func vaultReader(cfg config, chain solada.Chain, chainScale, currencyScale uint8) (monitor.VaultFunc, error) {
	convert := func(chainMinor int64) (int64, error) {
		return swap.ToCurrencyMinor(chainMinor, chainScale, currencyScale)
	}
	switch chain {
	case solada.ChainSolana:
		if cfg.solana.adapter != "solana" || cfg.sol.vaultAddress == "" {
			return nil, nil
		}
		w, err := solana.NewWatcher(solana.WatcherConfig{
			RPCURL:      cfg.sol.rpcURL,
			HTTPTimeout: cfg.sol.httpTimeout,
		})
		if err != nil {
			return nil, fmt.Errorf("solana vault reader: %w", err)
		}
		addr := cfg.sol.vaultAddress
		return func(ctx context.Context) (int64, error) {
			minor, err := w.Balance(ctx, addr)
			if err != nil {
				return 0, err
			}
			return convert(minor)
		}, nil
	case solada.ChainCardano:
		if cfg.cardano.adapter != "cardano" || cfg.ada.vaultAddress == "" {
			return nil, nil
		}
		var opts []cardano.ClientOption
		if cfg.ada.blockfrostURL != "" {
			opts = append(opts, cardano.WithBaseURL(cfg.ada.blockfrostURL))
		}
		client, err := cardano.NewClient(cfg.ada.blockfrostKey, opts...)
		if err != nil {
			return nil, fmt.Errorf("cardano vault reader: %w", err)
		}
		addr := cfg.ada.vaultAddress
		return func(ctx context.Context) (int64, error) {
			lovelace, err := client.AddressLovelace(ctx, addr)
			if err != nil {
				return 0, err
			}
			return convert(lovelace)
		}, nil
	}
	return nil, nil
}

// solanaLamportScale is lamports' own scale (1 SOL = 1e9 lamports), NOT
// solada.ScaleSOL (3): the escrow client (onchain/solana-escrow/client) is a
// generic on-chain client and its Balance returns raw lamports, unlike
// solada's own Solana watcher, which pre-converts to solada.ScaleSOL before
// vaultReader (above) ever sees it. Conflating the two here once cost a
// margin reading six orders of magnitude too high (docs/DECISIONS.md).
const solanaLamportScale = 9

// escrowReader wraps a chain's already-wired escrow client (set.Escrow) as a
// monitor.VaultFunc, converting its balance from the chain's OWN native
// minor units to the Clobber currency's. Unlike vaultReader it builds no
// client of its own: the escrow client already lives on the ChainSet the
// orchestrator uses to pay out, and the monitor only ever reads it. Nil
// outside escrow payout mode, where there is no separate escrow pool to add.
func escrowReader(set swap.ChainSet, currencyScale uint8) monitor.VaultFunc {
	if set.PayoutMode != swap.PayoutModeEscrow || set.Escrow == nil {
		return nil
	}
	var nativeScale uint8
	switch set.Chain {
	case solada.ChainSolana:
		nativeScale = solanaLamportScale
	case solada.ChainCardano:
		// Lovelace is exactly solada.ScaleADA (adapter.go: "ADA is scale 6:
		// lovelace exactly"), so this is not a coincidence to preserve by
		// reusing set.Scale, it is the same number for a documented reason.
		nativeScale = solada.ScaleADA
	default:
		return nil
	}
	esc := set.Escrow
	return func(ctx context.Context) (int64, error) {
		minor, err := esc.Balance(ctx)
		if err != nil {
			return 0, err
		}
		return swap.ToCurrencyMinor(minor, nativeScale, currencyScale)
	}
}

// daemonHandler is the daemon's whole HTTP surface: the swap API, plus the
// monitor's /metrics and /liquidity beside it. None asks for a credential,
// because this listener is localhost behind the dashboard's proxy, which
// forwards only the swap API to visitors; /metrics carries no address, no key
// and no visitor's business, and /liquidity (vault addresses, every swap's
// flows) is read by the dashboard's staff-only admin screen, server side.
func daemonHandler(api, metrics, liquidity http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", metrics)
	mux.Handle("GET /liquidity", liquidity)
	mux.Handle("/", api)
	return mux
}

// splitList reads a comma separated flag, trimming and dropping the empties, so
// "solada-mm, solada-mm2," is two references and not four.
func splitList(v string) []string {
	var out []string
	for _, item := range strings.Split(v, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

// cadence checks the two timings the real Cardano adapter constrains and
// returns the payout retry grace to run with. It is called before anything
// dials anything: a cadence that would abuse the free tier is a configuration
// mistake, and a configuration mistake belongs at startup.
func cadence(cfg config, log *slog.Logger) (time.Duration, error) {
	retryGrace := cfg.payoutRetryGrace
	if cfg.cardano.adapter != "cardano" {
		return retryGrace, nil
	}
	// Politeness is part of correctness on a free tier. The watcher's own
	// guard is off because this loop owns the cadence, so this loop is where
	// the floor has to hold, and it says so rather than quietly earning 429s.
	if cfg.poll < cardano.DefaultMinPollInterval {
		return 0, fmt.Errorf("-poll %s is faster than the Blockfrost free tier tolerates: "+
			"use %s or more with -chain-cardano cardano", cfg.poll, cardano.DefaultMinPollInterval)
	}
	if retryGrace < cfg.ada.recoveryGrace {
		// Sending again under the executor's own grace cannot pay twice (it
		// answers ErrUnresolved), it just spawns a sidecar to be told no, and
		// a sidecar is 217 MiB on a box that has a gigabyte.
		if log != nil {
			log.Info("raising the payout retry grace to the Cardano executor's own",
				"was", retryGrace, "now", cfg.ada.recoveryGrace)
		}
		retryGrace = cfg.ada.recoveryGrace
	}
	return retryGrace, nil
}

func run(cfg config) error {
	log := solada.NewLogger(os.Stderr, cfg.logLevel)

	retryGrace, err := cadence(cfg, log)
	if err != nil {
		return err
	}

	// Everything local comes first: the adapters, their keys and their
	// directories. A missing flag has to be a failure in the first second, not
	// after ten of them spent waiting on a cell that will then reveal it.
	chains, err := buildChains(cfg)
	if err != nil {
		return err
	}
	logEscrowWiring(log, cfg, chains)
	store, err := swap.Open(cfg.statePath)
	if err != nil {
		return err
	}

	admin := clobber.New(cfg.clobberURL, cfg.adminKey)
	trading := clobber.New(cfg.clobberURL, cfg.tradingKey)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	market, err := discoverWithRetry(ctx, trading, cfg.market, log)
	if err != nil {
		return err
	}
	log.Info("corridor market",
		"symbol", market.Symbol, "base", market.BaseCurrency, "base_scale", market.BaseScale,
		"settlement", market.SettlementCurrency, "settlement_scale", market.SettlementScale,
		"tick_minor", market.TickMinor, "lot_minor", market.LotMinor)

	// The liquidity monitor is built before the orchestrator and reads it back
	// through two closures: the orchestrator is the monitor's Events sink, and
	// the monitor asks the orchestrator for the quote and the poll times, so
	// exactly one of them can be constructed first.
	var orch *swap.Orchestrator
	currencies, err := monitorCurrencies(cfg, chains, market)
	if err != nil {
		return err
	}
	mon, err := monitor.New(monitor.Config{
		Corridor:   market.Symbol,
		Currencies: currencies,
		MMRefs:     splitList(cfg.mmAccounts),
		Swaps:      store,
		Ledger:     admin,
		Quote: func(ctx context.Context) (swap.Quote, int64, error) {
			return orch.Quote(ctx)
		},
		LastPolls:    func() map[solada.Chain]time.Time { return orch.LastPolls() },
		PriceScale:   market.PriceScale(),
		CollectEvery: cfg.collectEvery,
		Log:          log,
	})
	if err != nil {
		return err
	}

	// The cell signer is wired only in escrow mode; in custodial mode it stays
	// nil and swap.New never asks for it.
	var attestor swap.AttestationClient
	if escrowModeActive(cfg) {
		// The attestation endpoint is on clobberd's operator admin listener, so it
		// takes the operator token, not a tenant key. Fall back to the tenant admin
		// key only for the all-in-one dev shape where they are the same.
		token := cfg.attestationToken
		if token == "" {
			token = cfg.adminKey
		}
		attestor = swap.NewHTTPAttestationClient(cfg.attestationURL, token)
		log.Info("escrow payout mode",
			"attestation_url", cfg.attestationURL, "attestation_ttl", cfg.attestationTTL)
	}

	orch, err = swap.New(swap.Config{
		Store:             store,
		Market:            market,
		Admin:             admin,
		Trading:           trading,
		Chains:            chains,
		SwapTTL:           cfg.swapTTL,
		LateDepositGrace:  cfg.lateDepositGrace,
		TerminalRetention: cfg.terminalRetention,
		SweepDeposits:     cfg.sweepDeposits,
		SlippageBps:       cfg.slippageBps,
		OrderMode:         cfg.orderMode,
		RefUSDT:           cfg.refUSDT,
		AccountPrefix:     cfg.accountPrefix,
		QuoteTTL:          cfg.quoteTTL,
		Generation:        cfg.generation,
		Log:               log,
		Tenant:            cfg.tenant,
		Attestor:          attestor,
		AttestationTTL:    cfg.attestationTTL,

		MaxOpenSwaps:          cfg.maxOpenSwaps,
		MaxOpenSwapsPerIP:     cfg.maxOpenSwapsPerIP,
		MaxSwapsPerIPWindow:   cfg.maxSwapsPerIPWindow,
		CreationWindow:        cfg.creationWindow,
		TrustedClientIPHeader: cfg.trustedClientIPHdr,
		PayoutFloorMarginBps:  cfg.floorMarginBps,
		PayoutRetryGrace:      retryGrace,
		Events:                mon,
	})
	if err != nil {
		return err
	}

	ln, err := net.Listen("tcp", cfg.listen)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Handler: daemonHandler(orch.Handler(), mon.Handler(),
			mon.LiquidityHandler(monitor.LiquidityConfig{Chains: chains})),
		ReadHeaderTimeout: 10 * time.Second,
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()
	log.Info("soladad serving", "addr", ln.Addr().String(), "state", store.Path(), "chains", len(chains))

	if dd := monitor.NewNewRelic(mon, cfg.newrelicKey, cfg.newrelicRegion, splitList(cfg.tags)); dd != nil {
		dd.Logf = func(format string, args ...any) { log.Warn(fmt.Sprintf(format, args...)) }
		ddCtx, ddCancel := context.WithCancel(context.Background())
		ddDone := make(chan struct{})
		go func() {
			defer close(ddDone)
			dd.Run(ddCtx)
		}()
		defer func() {
			ddCancel()
			<-ddDone
		}()
		log.Info("datadog export on", "every", dd.Interval, "endpoint", dd.Endpoint, "corridor", market.Symbol)
	}

	go orch.Run(ctx, cfg.poll)

	select {
	case <-ctx.Done():
		log.Info("draining")
	case err := <-serveErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}

// discoverWithRetry gives clobberd a moment to come up: systemd starts both
// units at once, and a corridor that dies because its cell was two seconds
// behind is a corridor that flaps.
func discoverWithRetry(ctx context.Context, api swap.TradingAPI, symbol string, log *slog.Logger) (swap.Market, error) {
	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		if attempt > 0 {
			t := time.NewTimer(2 * time.Second)
			select {
			case <-ctx.Done():
				t.Stop()
				return swap.Market{}, ctx.Err()
			case <-t.C:
			}
		}
		m, err := swap.DiscoverMarket(ctx, api, symbol)
		if err == nil {
			return m, nil
		}
		lastErr = err
		log.Warn("discovering the market", "symbol", symbol, "err", err)
	}
	return swap.Market{}, fmt.Errorf("discovering market %s: %w", symbol, lastErr)
}

func envOr(getenv func(string) string, name, def string) string {
	if v := getenv(name); v != "" {
		return v
	}
	return def
}

func envInt(getenv func(string) string, name string, def int) int {
	if v := getenv(name); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func envInt64(getenv func(string) string, name string, def int64) int64 {
	if v := getenv(name); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
	}
	return def
}

func envDuration(getenv func(string) string, name string, def time.Duration) time.Duration {
	if v := getenv(name); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}

func envBool(getenv func(string) string, name string, def bool) bool {
	if v := getenv(name); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return def
}
