package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	solanago "github.com/gagliardetto/solana-go"

	"github.com/clobberhq/clobber/solada"
	"github.com/clobberhq/clobber/solada/attest"
	"github.com/clobberhq/clobber/solada/cardano"
	"github.com/clobberhq/clobber/solada/cardanosign"
	"github.com/clobberhq/clobber/solada/clobber"
	"github.com/clobberhq/clobber/solada/monitor"
	"github.com/clobberhq/clobber/solada/solana"
	"github.com/clobberhq/clobber/solada/swap"
)

func env(pairs map[string]string) func(string) string {
	return func(name string) string { return pairs[name] }
}

func TestFlagsFallBackToTheEnvironment(t *testing.T) {
	cfg, err := parseFlags(nil, env(map[string]string{
		"SOLADA_CLOBBER_ADMIN_KEY":   "ck_test_admin",
		"SOLADA_CLOBBER_TRADING_KEY": "ck_test_trading",
		"SOLADA_CLOBBER_URL":         "http://10.0.0.5:8080",
		"SOLADA_LISTEN":              "127.0.0.1:9090",
		"SOLADA_POLL":                "30s",
		"SOLADA_CARDANO_MIN":         "7.5",
	}))
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	if cfg.adminKey != "ck_test_admin" || cfg.tradingKey != "ck_test_trading" {
		t.Errorf("keys %q %q", cfg.adminKey, cfg.tradingKey)
	}
	if cfg.clobberURL != "http://10.0.0.5:8080" || cfg.listen != "127.0.0.1:9090" {
		t.Errorf("url %q listen %q", cfg.clobberURL, cfg.listen)
	}
	if cfg.poll != 30*time.Second {
		t.Errorf("poll %s", cfg.poll)
	}
	if cfg.cardano.min != "7.5" {
		t.Errorf("cardano min %q", cfg.cardano.min)
	}
}

func TestTerminalRetentionFlagParses(t *testing.T) {
	// The default is the safe 48h.
	def, err := parseFlags(nil, env(map[string]string{"SOLADA_CLOBBER_ADMIN_KEY": "k"}))
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	if def.terminalRetention != 48*time.Hour {
		t.Errorf("default terminal retention %s, want 48h", def.terminalRetention)
	}

	// The environment fills it in.
	fromEnv, err := parseFlags(nil, env(map[string]string{
		"SOLADA_CLOBBER_ADMIN_KEY":  "k",
		"SOLADA_TERMINAL_RETENTION": "72h",
	}))
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	if fromEnv.terminalRetention != 72*time.Hour {
		t.Errorf("env terminal retention %s, want 72h", fromEnv.terminalRetention)
	}

	// The flag beats the environment.
	fromFlag, err := parseFlags([]string{"-terminal-retention", "96h"},
		env(map[string]string{"SOLADA_CLOBBER_ADMIN_KEY": "k", "SOLADA_TERMINAL_RETENTION": "72h"}))
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	if fromFlag.terminalRetention != 96*time.Hour {
		t.Errorf("flag terminal retention %s, want 96h", fromFlag.terminalRetention)
	}
}

func TestSweepDepositsFlagDefaultsOnAndParses(t *testing.T) {
	// On by default: this is testnet and the sweep exercises the prod-critical
	// path while sparing the faucets.
	def, err := parseFlags(nil, env(map[string]string{"SOLADA_CLOBBER_ADMIN_KEY": "k"}))
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	if !def.sweepDeposits {
		t.Error("the deposit sweeper should be on by default")
	}

	// The environment can turn it off.
	fromEnv, err := parseFlags(nil, env(map[string]string{
		"SOLADA_CLOBBER_ADMIN_KEY": "k", "SOLADA_SWEEP_DEPOSITS": "false",
	}))
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	if fromEnv.sweepDeposits {
		t.Error("SOLADA_SWEEP_DEPOSITS=false should disable the sweeper")
	}

	// The flag beats the environment.
	fromFlag, err := parseFlags([]string{"-sweep-deposits=false"},
		env(map[string]string{"SOLADA_CLOBBER_ADMIN_KEY": "k", "SOLADA_SWEEP_DEPOSITS": "true"}))
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	if fromFlag.sweepDeposits {
		t.Error("-sweep-deposits=false should beat the environment")
	}
}

func TestRealAdaptersAreSweepersAndCarryTheVault(t *testing.T) {
	cfg := realChainsConfig(t)
	cfg.sol.vaultAddress = "So11111111111111111111111111111111111111112"
	cfg.ada.vaultAddress = "addr_test1vault"
	chains, err := buildChains(cfg)
	if err != nil {
		t.Fatalf("buildChains: %v", err)
	}
	type sweeper interface {
		SweepDepositToVault(ctx context.Context, swapID, vaultAddress string) (string, bool, error)
	}
	for chain, wantVault := range map[solada.Chain]string{
		solada.ChainSolana:  cfg.sol.vaultAddress,
		solada.ChainCardano: cfg.ada.vaultAddress,
	} {
		set := chains[chain]
		if set.VaultAddress != wantVault {
			t.Errorf("%s vault address = %q, want %q", chain, set.VaultAddress, wantVault)
		}
		if _, ok := set.Executor.(sweeper); !ok {
			t.Errorf("%s executor %T does not advertise the deposit sweeper", chain, set.Executor)
		}
	}
}

func TestFlagsBeatTheEnvironmentAndTradingDefaultsToAdmin(t *testing.T) {
	cfg, err := parseFlags([]string{"-listen", "127.0.0.1:1234", "-market", "SOL-ADA-2"},
		env(map[string]string{"SOLADA_CLOBBER_ADMIN_KEY": "ck_test_admin", "SOLADA_LISTEN": "127.0.0.1:9090"}))
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	if cfg.listen != "127.0.0.1:1234" || cfg.market != "SOL-ADA-2" {
		t.Errorf("listen %q market %q", cfg.listen, cfg.market)
	}
	if cfg.tradingKey != cfg.adminKey {
		t.Errorf("without a trading key the admin key stands in, got %q", cfg.tradingKey)
	}
}

func TestAnAdminKeyIsRequired(t *testing.T) {
	if _, err := parseFlags(nil, env(nil)); err == nil {
		t.Fatal("a daemon that cannot issue credits cannot run a corridor")
	}
}

func TestBuildChainsWiresTheFakesAndNamesWhatIsMissing(t *testing.T) {
	cfg, err := parseFlags(nil, env(map[string]string{"SOLADA_CLOBBER_ADMIN_KEY": "k"}))
	if err != nil {
		t.Fatal(err)
	}
	chains, err := buildChains(cfg)
	if err != nil {
		t.Fatalf("buildChains: %v", err)
	}
	if len(chains) != 2 {
		t.Fatalf("wired %d chains, want both edges", len(chains))
	}
	sol := chains[solada.ChainSolana]
	if sol.Watcher == nil || sol.Executor == nil || sol.Addresses == nil {
		t.Fatal("a chain set needs all three adapters")
	}
	if sol.Scale != solada.ScaleSOL || chains[solada.ChainCardano].Scale != solada.ScaleADA {
		t.Errorf("scales %d and %d must come from the adapter contract, never from a literal",
			sol.Scale, chains[solada.ChainCardano].Scale)
	}
	// The bounds are configured as decimal strings and parsed at the chain's
	// own scale, so a scale change cannot silently rescale the corridor.
	wantMin, err := clobber.ParseMinor("0.01", solada.ScaleSOL)
	if err != nil {
		t.Fatal(err)
	}
	if sol.MinMinor != wantMin || sol.MinPayoutMinor != wantMin {
		t.Errorf("solana min %d and payout floor %d, want %d", sol.MinMinor, sol.MinPayoutMinor, wantMin)
	}

	cfg.solana.adapter = "solana"
	if _, err := buildChains(cfg); err == nil || !strings.Contains(err.Error(), "-solana-keystore") {
		t.Fatalf("the real adapter without its configuration must say which flag is missing, got %v", err)
	}
	cfg.solana.adapter = "nonsense"
	if _, err := buildChains(cfg); err == nil {
		t.Fatal("an unknown adapter must be refused")
	}
	cfg.solana.adapter, cfg.cardano.adapter = "off", "off"
	if _, err := buildChains(cfg); err == nil {
		t.Fatal("with both chains off there is no corridor")
	}
}

func TestBuildChainsRefusesAnAmountThatIsNotDecimal(t *testing.T) {
	cfg, err := parseFlags([]string{"-cardano-min", "five ada"}, env(map[string]string{"SOLADA_CLOBBER_ADMIN_KEY": "k"}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := buildChains(cfg); err == nil {
		t.Fatal("a bound that is not a decimal amount must fail at startup, not at the first swap")
	}
}

func TestPayoutModeFlagDefaultsToCustodialAndPlumbsThrough(t *testing.T) {
	// The default is the v0 custodial mode, and it leaves the chain sets with no
	// escrow wired, so the corridor behaves exactly as before v2.
	def, err := parseFlags(nil, env(map[string]string{"SOLADA_CLOBBER_ADMIN_KEY": "k"}))
	if err != nil {
		t.Fatal(err)
	}
	if def.payoutMode != string(swap.PayoutModeCustodial) {
		t.Errorf("default payout mode %q, want custodial", def.payoutMode)
	}
	chains, err := buildChains(def)
	if err != nil {
		t.Fatal(err)
	}
	for c, set := range chains {
		if set.PayoutMode != swap.PayoutModeCustodial {
			t.Errorf("chain %s mode %q, want custodial", c, set.PayoutMode)
		}
		if set.Escrow != nil {
			t.Errorf("chain %s has an escrow wired in the custodial default", c)
		}
	}

	// The environment fills it in, and a flag beats the environment.
	fromEnv, err := parseFlags(nil, env(map[string]string{
		"SOLADA_CLOBBER_ADMIN_KEY": "k", "SOLADA_PAYOUT_MODE": "escrow",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if fromEnv.payoutMode != "escrow" {
		t.Errorf("env payout mode %q, want escrow", fromEnv.payoutMode)
	}
	fromFlag, err := parseFlags([]string{"-payout-mode", "custodial"},
		env(map[string]string{"SOLADA_CLOBBER_ADMIN_KEY": "k", "SOLADA_PAYOUT_MODE": "escrow"}))
	if err != nil {
		t.Fatal(err)
	}
	if fromFlag.payoutMode != "custodial" {
		t.Errorf("flag payout mode %q, want the flag to beat the environment", fromFlag.payoutMode)
	}
}

func TestBuildChainsWiresTheFakeEscrowInEscrowMode(t *testing.T) {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := parseFlags([]string{
		"-payout-mode", "escrow",
		"-cell-pubkey", base64.StdEncoding.EncodeToString(pub),
	}, env(map[string]string{"SOLADA_CLOBBER_ADMIN_KEY": "k"}))
	if err != nil {
		t.Fatal(err)
	}
	chains, err := buildChains(cfg)
	if err != nil {
		t.Fatalf("buildChains: %v", err)
	}
	for c, set := range chains {
		if set.PayoutMode != swap.PayoutModeEscrow {
			t.Errorf("chain %s mode %q, want escrow", c, set.PayoutMode)
		}
		if set.Escrow == nil {
			t.Errorf("chain %s in escrow mode has no escrow client wired", c)
		}
	}
}

func TestEscrowModeNeedsACellKeyForTheFakeAndDefersRealAdapters(t *testing.T) {
	// The fake adapter in escrow mode without a cell key is refused, by flag name.
	noKey, err := parseFlags([]string{"-payout-mode", "escrow"},
		env(map[string]string{"SOLADA_CLOBBER_ADMIN_KEY": "k"}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := buildChains(noKey); err == nil || !strings.Contains(err.Error(), "-cell-pubkey") {
		t.Fatalf("escrow mode with the fake adapter and no cell key must name -cell-pubkey, got %v", err)
	}

	// The real Solana adapter in escrow mode is wired: without its escrow program
	// id it is refused by flag name (the client cannot be built without it).
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	real, err := parseFlags([]string{
		"-chain-solana", "solana",
		"-chain-cardano", "off",
		"-solana-keystore", filepath.Join(dir, "keys"),
		"-solana-state", filepath.Join(dir, "state"),
		"-solana-vault-key", solanaVaultKey(t),
		"-payout-mode", "escrow",
		"-cell-pubkey", base64.StdEncoding.EncodeToString(pub),
	}, env(map[string]string{"SOLADA_CLOBBER_ADMIN_KEY": "k"}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := buildChains(real); err == nil || !strings.Contains(err.Error(), "-solana-escrow-program-id") {
		t.Fatalf("the real Solana escrow adapter must name -solana-escrow-program-id when it is unset, got %v", err)
	}
}

// The wiring tests below construct the real adapter sets. Nothing here touches
// a network: every constructor in solada/solana, solada/cardano and
// solada/cardanosign is lazy about IO, so building one only reads what is on
// disk (a keystore directory, a vault key, the sidecar script) and the first
// RPC call is the first swap's.

// solanaVaultKey mints a real ed25519 keypair through the solana package's own
// address source and returns the file it wrote, which is exactly the format the
// executor expects of a vault key.
func solanaVaultKey(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	src, err := solana.NewAddressSource(dir)
	if err != nil {
		t.Fatalf("minting a vault key: %v", err)
	}
	if _, err := src.NewDepositAddress(context.Background(), "vault"); err != nil {
		t.Fatalf("minting a vault key: %v", err)
	}
	return filepath.Join(dir, "vault.json")
}

// sidecarScript is the real signer script in this repo. It has to exist for the
// executor to build, which is the one deploy prerequisite Go can check; the
// other one, npm ci inside that directory, it cannot.
func sidecarScript(t *testing.T) string {
	t.Helper()
	path, err := filepath.Abs(filepath.Join("..", "..", "cardanosign", "sidecar", "index.js"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Skipf("the sidecar script is not in this checkout: %v", err)
	}
	return path
}

// realChainsConfig selects both real adapter sets with every required path
// pointing somewhere a test can write.
func realChainsConfig(t *testing.T) config {
	t.Helper()
	dir := t.TempDir()
	cfg, err := parseFlags([]string{
		"-chain-solana", "solana",
		"-chain-cardano", "cardano",
		"-solana-keystore", filepath.Join(dir, "solana-keys"),
		"-solana-state", filepath.Join(dir, "solana-payouts"),
		"-solana-vault-key", solanaVaultKey(t),
		"-blockfrost-key", "preprodTESTKEY",
		"-cardano-keystore", filepath.Join(dir, "cardano-keys"),
		"-cardano-state", filepath.Join(dir, "cardano-payouts"),
		"-cardano-vault-key", filepath.Join(dir, "vault.skey"),
		"-cardano-sidecar", sidecarScript(t),
	}, env(map[string]string{"SOLADA_CLOBBER_ADMIN_KEY": "k"}))
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	return cfg
}

func TestBuildChainsWiresTheRealAdapters(t *testing.T) {
	cfg := realChainsConfig(t)
	chains, err := buildChains(cfg)
	if err != nil {
		t.Fatalf("buildChains: %v", err)
	}

	sol := chains[solada.ChainSolana]
	if _, ok := sol.Watcher.(*solana.Watcher); !ok {
		t.Errorf("solana watcher is %T", sol.Watcher)
	}
	if _, ok := sol.Executor.(*solana.Executor); !ok {
		t.Errorf("solana executor is %T", sol.Executor)
	}
	if _, ok := sol.Addresses.(*solana.AddressSource); !ok {
		t.Errorf("solana address source is %T", sol.Addresses)
	}
	// The real explorer template survives; only the fake clears it.
	if !strings.Contains(sol.ExplorerTx, "explorer.solana.com") {
		t.Errorf("solana explorer %q", sol.ExplorerTx)
	}

	ada := chains[solada.ChainCardano]
	if _, ok := ada.Watcher.(*cardano.Watcher); !ok {
		t.Errorf("cardano watcher is %T", ada.Watcher)
	}
	if _, ok := ada.Executor.(*cardanosign.Executor); !ok {
		t.Errorf("cardano executor is %T", ada.Executor)
	}
	if ks, ok := ada.Addresses.(*cardanosign.KeyStore); !ok {
		t.Errorf("cardano address source is %T", ada.Addresses)
	} else if ks.Network() != cardanosign.NetworkPreprod {
		t.Errorf("the keystore derives addresses for %q, want preprod", ks.Network())
	}
	// The scales still come from the adapter contract, and the depth is the
	// one number the page shows as confirmations_needed.
	if sol.Scale != solada.ScaleSOL || ada.Scale != solada.ScaleADA {
		t.Errorf("scales %d and %d", sol.Scale, ada.Scale)
	}
	if ada.Confirmations != 15 {
		t.Errorf("confirmations_needed %d, want the default depth of 15", ada.Confirmations)
	}

	// The directories are created eagerly: one that cannot be written to is a
	// startup problem, not a first swap problem.
	for _, dir := range []string{cfg.sol.keystoreDir, cfg.sol.stateDir, cfg.ada.keystoreDir, cfg.ada.stateDir} {
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			t.Errorf("%s was not created: %v", dir, err)
		}
	}
}

func TestCardanoDepthDrivesTheConfirmationCount(t *testing.T) {
	cfg, err := parseFlags([]string{"-cardano-depth", "30"}, env(map[string]string{"SOLADA_CLOBBER_ADMIN_KEY": "k"}))
	if err != nil {
		t.Fatal(err)
	}
	chains, err := buildChains(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got := chains[solada.ChainCardano].Confirmations; got != 30 {
		t.Errorf("confirmations_needed %d, want the configured depth of 30", got)
	}
}

func TestMissingRealAdapterConfigNamesTheFlag(t *testing.T) {
	cases := []struct {
		what  string
		blank func(*config)
		flag  string
	}{
		{"solana keystore", func(c *config) { c.sol.keystoreDir = "" }, "-solana-keystore"},
		{"solana state", func(c *config) { c.sol.stateDir = "" }, "-solana-state"},
		{"solana vault key", func(c *config) { c.sol.vaultKey = "" }, "-solana-vault-key"},
		{"blockfrost key", func(c *config) { c.ada.blockfrostKey = "" }, "-blockfrost-key"},
		{"cardano keystore", func(c *config) { c.ada.keystoreDir = "" }, "-cardano-keystore"},
		{"cardano state", func(c *config) { c.ada.stateDir = "" }, "-cardano-state"},
		{"cardano sidecar", func(c *config) { c.ada.sidecarScript = "" }, "-cardano-sidecar"},
	}
	for _, c := range cases {
		t.Run(c.what, func(t *testing.T) {
			cfg := realChainsConfig(t)
			c.blank(&cfg)
			_, err := buildChains(cfg)
			if err == nil {
				t.Fatalf("a missing %s must fail at startup, not at the first swap", c.what)
			}
			if !strings.Contains(err.Error(), c.flag) {
				t.Errorf("the error must name %s, got: %v", c.flag, err)
			}
		})
	}
}

func TestCardanoVaultIsNamedExactlyOnce(t *testing.T) {
	cfg := realChainsConfig(t)
	cfg.ada.vaultKey, cfg.ada.vaultMnemonic = "", ""
	if _, err := buildChains(cfg); err == nil || !strings.Contains(err.Error(), "-cardano-vault-key") {
		t.Fatalf("a vault named by neither must fail naming the flags, got %v", err)
	}
	cfg = realChainsConfig(t)
	cfg.ada.vaultMnemonic = filepath.Join(t.TempDir(), "words.txt")
	if _, err := buildChains(cfg); err == nil || !strings.Contains(err.Error(), "exactly one") {
		t.Fatalf("a vault named by both must fail, got %v", err)
	}
}

func TestUnknownCardanoNetworkIsRefused(t *testing.T) {
	cfg := realChainsConfig(t)
	cfg.ada.network = "testnet"
	_, err := buildChains(cfg)
	if err == nil || !strings.Contains(err.Error(), "-cardano-network") {
		t.Fatalf("an unknown network must be refused by name, got %v", err)
	}
}

func TestAnAdapterOnTheWrongEdgeIsRefused(t *testing.T) {
	cfg := realChainsConfig(t)
	cfg.solana.adapter = "cardano"
	if _, err := buildChains(cfg); err == nil || !strings.Contains(err.Error(), "does not belong") {
		t.Fatalf("the cardano adapter on the Solana edge must be refused, got %v", err)
	}
}

func TestCadenceProtectsTheFreeTierAndTheSidecar(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	base, err := parseFlags([]string{"-chain-cardano", "cardano", "-poll", "2s"},
		env(map[string]string{"SOLADA_CLOBBER_ADMIN_KEY": "k"}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cadence(base, log); err == nil || !strings.Contains(err.Error(), "-poll") {
		t.Fatalf("a poll under the free tier floor must be refused by name, got %v", err)
	}

	// With the fake chain the same cadence is nobody's business but ours.
	fakeCfg, err := parseFlags([]string{"-poll", "2s"}, env(map[string]string{"SOLADA_CLOBBER_ADMIN_KEY": "k"}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cadence(fakeCfg, log); err != nil {
		t.Fatalf("the fake chain has no free tier to protect: %v", err)
	}

	// A retry grace under the executor's own is raised, so a resend never
	// spawns a sidecar just to be told the previous attempt is unresolved.
	short, err := parseFlags([]string{"-chain-cardano", "cardano", "-payout-retry-grace", "30s"},
		env(map[string]string{"SOLADA_CLOBBER_ADMIN_KEY": "k"}))
	if err != nil {
		t.Fatal(err)
	}
	grace, err := cadence(short, log)
	if err != nil {
		t.Fatal(err)
	}
	if grace != cardanosign.DefaultRecoveryGrace {
		t.Errorf("retry grace %s, want it raised to the executor's %s", grace, cardanosign.DefaultRecoveryGrace)
	}

	// A longer one is left alone.
	long, err := parseFlags([]string{"-chain-cardano", "cardano", "-payout-retry-grace", "20m"},
		env(map[string]string{"SOLADA_CLOBBER_ADMIN_KEY": "k"}))
	if err != nil {
		t.Fatal(err)
	}
	if grace, err := cadence(long, log); err != nil || grace != 20*time.Minute {
		t.Errorf("retry grace %s, %v", grace, err)
	}
}

// The liquidity monitor's wiring. The corridor's own numbers live in
// solada/monitor; what is checked here is that this file hands it the right
// currencies, the right scales, and a vault reader only when there really is a
// chain and an address to read.

func TestMonitorFlagsFallBackToTheEnvironment(t *testing.T) {
	cfg, err := parseFlags(nil, env(map[string]string{
		"SOLADA_CLOBBER_ADMIN_KEY":     "k",
		"SOLADA_SOLANA_VAULT_ADDRESS":  "So11111111111111111111111111111111111111112",
		"SOLADA_CARDANO_VAULT_ADDRESS": "addr_test1vault",
		"SOLADA_MM_ACCOUNTS":           "solada-mm, solada-mm2,",
		"SOLADA_MONITOR_COLLECT_EVERY": "90s",
		"SOLADA_NEWRELIC_LICENSE_KEY":  "dd_key",
		"SOLADA_NEWRELIC_REGION":       "eu",
		"SOLADA_TAGS":                  "env:sandbox,role:corridor",
	}))
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	if cfg.sol.vaultAddress != "So11111111111111111111111111111111111111112" || cfg.ada.vaultAddress != "addr_test1vault" {
		t.Errorf("vault addresses %q %q", cfg.sol.vaultAddress, cfg.ada.vaultAddress)
	}
	if got := splitList(cfg.mmAccounts); len(got) != 2 || got[0] != "solada-mm" || got[1] != "solada-mm2" {
		t.Errorf("mm accounts %v, want the two names with the blanks dropped", got)
	}
	if cfg.collectEvery != 90*time.Second {
		t.Errorf("collect every %s", cfg.collectEvery)
	}
	if cfg.newrelicKey != "dd_key" || cfg.newrelicRegion != "eu" {
		t.Errorf("newrelic %q %q", cfg.newrelicKey, cfg.newrelicRegion)
	}
	if got := splitList(cfg.tags); len(got) != 2 || got[1] != "role:corridor" {
		t.Errorf("tags %v", got)
	}
}

func TestMonitorDefaultsAreTheQuietOnes(t *testing.T) {
	cfg, err := parseFlags(nil, env(map[string]string{"SOLADA_CLOBBER_ADMIN_KEY": "k"}))
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	if cfg.newrelicKey != "" {
		t.Error("Datadog must be off unless a key says otherwise")
	}
	if cfg.newrelicRegion != "" {
		t.Errorf("datadog site %q", cfg.newrelicRegion)
	}
	if cfg.collectEvery != monitor.DefaultCollectEvery {
		t.Errorf("collect every %s, want the package default", cfg.collectEvery)
	}
	if cfg.mmAccounts != "solada-mm" {
		t.Errorf("mm accounts %q, want the bootstrap's own reference", cfg.mmAccounts)
	}
	if cfg.sol.vaultAddress != "" || cfg.ada.vaultAddress != "" {
		t.Error("a vault address has no default worth guessing")
	}
}

func TestMetricsSitsBesideTheSwapAPI(t *testing.T) {
	hit := ""
	mark := func(name string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hit = name })
	}
	h := daemonHandler(mark("api"), mark("metrics"), mark("liquidity"))
	for _, c := range []struct {
		method, path, want string
	}{
		{http.MethodGet, "/metrics", "metrics"},
		{http.MethodGet, "/liquidity", "liquidity"},
		{http.MethodPost, "/liquidity", "api"},
		{http.MethodGet, "/quote", "api"},
		{http.MethodGet, "/healthz", "api"},
		{http.MethodPost, "/swaps", "api"},
		{http.MethodGet, "/swaps/sw_1", "api"},
		// Anything else falls through to the API, which answers for it exactly
		// as it did before /metrics existed.
		{http.MethodPost, "/metrics", "api"},
	} {
		hit = ""
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(c.method, c.path, nil))
		if hit != c.want {
			t.Errorf("%s %s went to %q, want %q", c.method, c.path, hit, c.want)
		}
	}
}

// demoMarket is the corridor's market as the bootstrap creates it.
func demoMarket() swap.Market {
	return swap.Market{
		Symbol: "SOL-ADA", BaseCurrency: "SOL", SettlementCurrency: "ADA",
		BaseScale: 3, SettlementScale: 6, TickMinor: 10_000, LotMinor: 1,
	}
}

func TestMonitorCurrenciesCarryTheLedgersOwnScales(t *testing.T) {
	cfg, err := parseFlags(nil, env(map[string]string{"SOLADA_CLOBBER_ADMIN_KEY": "k"}))
	if err != nil {
		t.Fatal(err)
	}
	chains, err := buildChains(cfg)
	if err != nil {
		t.Fatal(err)
	}
	currencies, err := monitorCurrencies(cfg, chains, demoMarket())
	if err != nil {
		t.Fatalf("monitorCurrencies: %v", err)
	}
	if len(currencies) != 2 {
		t.Fatalf("want one entry per chain, got %d", len(currencies))
	}
	for _, c := range currencies {
		switch c.Chain {
		case solada.ChainSolana:
			if c.Code != "SOL" || c.Scale != 3 {
				t.Errorf("solana entry %+v, want SOL at the currency's scale 3", c)
			}
		case solada.ChainCardano:
			if c.Code != "ADA" || c.Scale != 6 {
				t.Errorf("cardano entry %+v, want ADA at the currency's scale 6", c)
			}
		}
		// A fake chain has no vault to read.
		if c.Vault != nil {
			t.Errorf("%s got a vault reader without a real chain", c.Chain)
		}
	}
}

func TestVaultReadersAttachOnlyWithARealChainAndAnAddress(t *testing.T) {
	cfg := realChainsConfig(t)
	chains, err := buildChains(cfg)
	if err != nil {
		t.Fatal(err)
	}
	// Real adapters, no addresses: the corridor runs and the monitor simply has
	// no proof of reserves to report.
	currencies, err := monitorCurrencies(cfg, chains, demoMarket())
	if err != nil {
		t.Fatalf("monitorCurrencies: %v", err)
	}
	for _, c := range currencies {
		if c.Vault != nil {
			t.Errorf("%s got a vault reader with no address configured", c.Chain)
		}
	}

	cfg.sol.vaultAddress = "So11111111111111111111111111111111111111112"
	cfg.ada.vaultAddress = "addr_test1vault"
	withAddresses, err := monitorCurrencies(cfg, chains, demoMarket())
	if err != nil {
		t.Fatalf("monitorCurrencies: %v", err)
	}
	for _, c := range withAddresses {
		if c.Vault == nil {
			t.Errorf("%s has an address and a real chain and still no vault reader", c.Chain)
		}
	}
}

// stubEscrow is an escrow that does nothing except know where it lives, which is the only
// thing logEscrowWiring asks of one.
type stubEscrow struct{ escrow, vault solanago.PublicKey }

func (stubEscrow) Fund(context.Context, int64) (string, error)           { return "", nil }
func (stubEscrow) Payout(context.Context, attest.Signed) (string, error) { return "", nil }
func (stubEscrow) IsRedeemed(context.Context, string) (bool, error)      { return false, nil }
func (stubEscrow) Balance(context.Context) (int64, error)                { return 0, nil }
func (s stubEscrow) EscrowAddress() solanago.PublicKey                   { return s.escrow }
func (s stubEscrow) VaultAddress() solanago.PublicKey                    { return s.vault }

// The Solana authority is the one escrow key that is optional, and an absent one silently
// derives the escrow PDA from the payer, which is how 2026-08-26 spent an evening on
// AccountNotInitialized 3012. Absent, the startup line is a warning that says so; given, it is
// an info line naming the authority. Either way it names the PDA the client will use.
func TestEscrowWiringLineNamesWhatWasDerived(t *testing.T) {
	pda := solanago.NewWallet().PublicKey()
	vault := solanago.NewWallet().PublicKey()
	chains := map[solada.Chain]swap.ChainSet{
		solada.ChainSolana: {
			Chain: solada.ChainSolana, PayoutMode: swap.PayoutModeEscrow,
			Escrow: stubEscrow{escrow: pda, vault: vault},
		},
	}

	var buf strings.Builder
	cfg := config{solEscrowProgramID: "Prog111", solEscrowAuthority: ""}
	logEscrowWiring(solada.NewLogger(&buf, "debug"), cfg, chains)
	line := buf.String()
	if !strings.Contains(line, `"level":"warn"`) {
		t.Fatalf("an unset authority is not a warning: %s", line)
	}
	for _, want := range []string{`"message":"escrow wiring"`, `"chain":"solana"`,
		"derived from the payer", pda.String(), vault.String()} {
		if !strings.Contains(line, want) {
			t.Fatalf("the line is missing %q: %s", want, line)
		}
	}

	buf.Reset()
	cfg.solEscrowAuthority = "Auth111"
	logEscrowWiring(solada.NewLogger(&buf, "debug"), cfg, chains)
	line = buf.String()
	if !strings.Contains(line, `"level":"info"`) || !strings.Contains(line, `"authority":"Auth111"`) {
		t.Fatalf("a configured authority should be an info line naming it: %s", line)
	}
}

// A custodial leg, and an escrow leg with no real client behind it, say nothing misleading.
func TestEscrowWiringLineStaysQuietWhereThereIsNothingToSay(t *testing.T) {
	var buf strings.Builder
	logEscrowWiring(solada.NewLogger(&buf, "debug"), config{}, map[solada.Chain]swap.ChainSet{
		solada.ChainSolana: {Chain: solada.ChainSolana}, // custodial: no line at all
		solada.ChainCardano: {
			Chain: solada.ChainCardano, PayoutMode: swap.PayoutModeEscrow,
			Escrow: stubEscrow{}, // the fake escrow: no script address to name
		},
	})
	line := buf.String()
	if strings.Count(line, "escrow wiring") != 1 {
		t.Fatalf("want exactly one line, for the escrow leg: %s", line)
	}
	if strings.Contains(line, "script_address") || strings.Contains(line, "solana") {
		t.Fatalf("the line invents fields it does not have: %s", line)
	}
}
