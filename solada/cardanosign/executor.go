package cardanosign

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/clobberhq/clobber/solada"
)

// DefaultMetadataLabel is the Cardano transaction metadata label the executor
// stamps the withdrawal id under.
//
// 1397507137 is 0x534C4441, the big endian ASCII of "SLDA" (Solada). It is not
// in the CIP-10 registry and nothing else on preprod uses it, which is the
// whole point: Status recovers a lost payout by paging
// GET /metadata/txs/labels/1397507137, so the label has to be effectively ours
// alone. A popular label (674, the CIP-20 message label, is the tempting one)
// would bury our transaction under everyone else's and make the search useless.
//
// The value under the label is {"v":1,"wid":"<withdrawal id>"}. Both keys and
// the id stay well inside the 64 byte limit Cardano puts on metadata strings.
const DefaultMetadataLabel = "1397507137"

// Default knobs. FinalDepth matches the corridor spec in
// docs/solada-demo-plan.md: Cardano finality is a depth of 15 blocks.
const (
	DefaultFinalDepth     = 15
	DefaultSidecarTimeout = 120 * time.Second
	DefaultRecoveryGrace  = 3 * time.Minute
	defaultSearchPages    = 20
	metadataPageSize      = 100
	// DefaultSweepMinLovelace is the floor below which a deposit address is not
	// worth sweeping. A drain leaves the whole balance minus the fee at the vault
	// as a single change output, which must itself clear the protocol's min-ada
	// (about one ADA); two ADA gives that plus fee head room. A balance under it
	// is treated as dust and left where it is.
	DefaultSweepMinLovelace = 2_000_000
)

// Errors the caller is expected to branch on.
var (
	// ErrUnresolved means a previous attempt for this withdrawal id may or
	// may not have paid, and the chain has not shown its hand yet. The caller
	// retries later. It never means "not paid".
	ErrUnresolved = errors.New("cardanosign: previous payout attempt unresolved, refusing to pay twice")
	// ErrConflict means this withdrawal id was already used for a different
	// address or amount. The withdrawal id is the identity of the payout, so
	// reusing it with new terms is a caller bug, not a retry.
	ErrConflict = errors.New("cardanosign: withdrawal id already used with different terms")
)

// maxSidecarAmount is the largest amount the sidecar can carry. amount_lovelace
// crosses the boundary as a JSON number and JavaScript numbers are exact only
// up to 2^53-1, so anything larger is refused here rather than silently
// rounded. 2^53-1 lovelace is about 9 billion ADA, far above any demo payout.
const maxSidecarAmount = int64(1)<<53 - 1

// Config configures an Executor.
type Config struct {
	// StateDir holds one JSON intent record per withdrawal id. Required.
	StateDir string
	// Network is the Cardano network. Required.
	Network Network
	// BlockfrostKey is the project key for Network. Required in production.
	BlockfrostKey string
	// BlockfrostURL overrides Network.BlockfrostURL(), for tests.
	BlockfrostURL string
	// HTTP overrides the Blockfrost HTTP client.
	HTTP *Blockfrost

	// VaultKeyFile is a file holding a CIP-5 ed25519_sk bech32 key, the
	// format KeyStore writes. Exactly one of VaultKeyFile and
	// VaultMnemonicFile is required.
	VaultKeyFile string
	// VaultMnemonicFile is a file holding a BIP-39 mnemonic. The sidecar
	// derives the enterprise address from it, matching KeyStore's addresses.
	VaultMnemonicFile string

	// Keystore is the per-swap deposit keystore. Set it to make this executor the
	// deposit sweeper too: SweepDepositToVault resolves a swap's deposit key and
	// address through it to drain that address into the vault. Left nil, the
	// executor only pays; it never sweeps.
	Keystore *KeyStore
	// SweepMinLovelace is the smallest deposit-address balance worth sweeping.
	// Below it the address holds nothing, or dust a sweep could not build into a
	// valid min-ada output, so SweepDepositToVault reports swept=false and signs
	// nothing. Zero means DefaultSweepMinLovelace.
	SweepMinLovelace int64

	// NodeBin is the interpreter for the sidecar, "node" by default.
	NodeBin string
	// SidecarScript is the path to sidecar/index.js. Required.
	SidecarScript string
	// SidecarTimeout caps one invocation. DefaultSidecarTimeout by default.
	SidecarTimeout time.Duration

	// MetadataLabel overrides DefaultMetadataLabel.
	MetadataLabel string
	// FinalDepth is the block depth at which a payout is PayoutFinal.
	// DefaultFinalDepth by default.
	FinalDepth int64
	// RecoveryGrace is how long an unresolved attempt is left alone before a
	// fresh send is allowed, once metadata recovery has come up empty. It
	// exists because a transaction can sit in the mempool, invisible to the
	// metadata index, for a while after the sidecar died.
	// DefaultRecoveryGrace by default.
	RecoveryGrace time.Duration
	// SearchPages caps the metadata pages (100 transactions each) one recovery
	// search reads before it gives up and errors rather than guess. The label
	// stream is permanent chain history and only grows, so this is the budget
	// that has to stay ahead of it: at demo volumes it is years of headroom,
	// but a busy label would need raising, and exhausting it is a loud error
	// on purpose. defaultSearchPages by default.
	SearchPages int

	// Now is the clock, for tests.
	Now func() time.Time

	// runner is the injection seam for tests; nil means spawn NodeBin.
	runner sidecarRunner
}

// Executor sends ADA payouts and resolves them. It implements solada.Executor.
//
// The idempotency contract is "never two payments for one WithdrawalID", and
// it is held by three things working together: an intent record written to
// disk BEFORE the sidecar is invoked, a withdrawal id stamped into the
// transaction's metadata so the chain itself remembers the mapping, and a
// refusal to send while a previous attempt's outcome is unknown.
type Executor struct {
	cfg   Config
	store *recordStore
	bf    *Blockfrost
	run   sidecarRunner
	now   func() time.Time

	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

var _ solada.Executor = (*Executor)(nil)

// New builds an Executor.
func New(cfg Config) (*Executor, error) {
	if err := cfg.Network.check(); err != nil {
		return nil, err
	}
	store, err := newRecordStore(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	if cfg.runner == nil {
		if cfg.SidecarScript == "" {
			return nil, errors.New("cardanosign: sidecar script path is required")
		}
		if (cfg.VaultKeyFile == "") == (cfg.VaultMnemonicFile == "") {
			return nil, errors.New("cardanosign: exactly one of VaultKeyFile and VaultMnemonicFile is required")
		}
	}
	bf := cfg.HTTP
	if bf == nil {
		url := cfg.BlockfrostURL
		if url == "" {
			url = cfg.Network.BlockfrostURL()
		}
		bf = &Blockfrost{BaseURL: url, ProjectID: cfg.BlockfrostKey}
	}
	if cfg.MetadataLabel == "" {
		cfg.MetadataLabel = DefaultMetadataLabel
	}
	if cfg.FinalDepth <= 0 {
		cfg.FinalDepth = DefaultFinalDepth
	}
	if cfg.SidecarTimeout <= 0 {
		cfg.SidecarTimeout = DefaultSidecarTimeout
	}
	if cfg.RecoveryGrace <= 0 {
		cfg.RecoveryGrace = DefaultRecoveryGrace
	}
	if cfg.SearchPages <= 0 {
		cfg.SearchPages = defaultSearchPages
	}
	if cfg.SweepMinLovelace <= 0 {
		cfg.SweepMinLovelace = DefaultSweepMinLovelace
	}
	if cfg.NodeBin == "" {
		cfg.NodeBin = "node"
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	runner := cfg.runner
	if runner == nil {
		script, err := filepath.Abs(cfg.SidecarScript)
		if err != nil {
			return nil, fmt.Errorf("cardanosign: sidecar script path: %w", err)
		}
		if _, err := os.Stat(script); err != nil {
			return nil, fmt.Errorf("cardanosign: sidecar script: %w", err)
		}
		runner = &execRunner{bin: cfg.NodeBin, script: script, timeout: cfg.SidecarTimeout}
	}
	return &Executor{
		cfg:   cfg,
		store: store,
		bf:    bf,
		run:   runner,
		now:   now,
		locks: map[string]*sync.Mutex{},
	}, nil
}

// MetadataLabel is the label this executor stamps and searches.
func (e *Executor) MetadataLabel() string { return e.cfg.MetadataLabel }

func (e *Executor) lockFor(id string) *sync.Mutex {
	e.mu.Lock()
	defer e.mu.Unlock()
	m, ok := e.locks[id]
	if !ok {
		m = &sync.Mutex{}
		e.locks[id] = m
	}
	return m
}

// Send pays a withdrawal, at most once per WithdrawalID, ever.
//
// The order is fixed and load bearing:
//
//  1. Validate, then take the per withdrawal lock so two goroutines cannot
//     race through the checks below.
//  2. If a record exists, resolve it first (Status). A payout the chain has
//     already accepted is returned as is. A record whose outcome is unknown
//     stops here with ErrUnresolved rather than paying again.
//  3. If no record exists, still ask the chain once: the state directory could
//     have been restored from an older backup, and the metadata stamp is the
//     authority.
//  4. Persist the intent (withdrawal id, target, amount) BEFORE the sidecar
//     is invoked, so a crash at any point after this leaves a trace to
//     recover from.
//  5. Invoke the sidecar once, record what it said.
func (e *Executor) Send(ctx context.Context, p solada.Payout) (string, error) {
	if err := e.validate(p); err != nil {
		return "", err
	}

	lock := e.lockFor(p.WithdrawalID)
	lock.Lock()
	defer lock.Unlock()

	rec, err := e.store.load(p.WithdrawalID)
	switch {
	case err == nil:
		if rec.ToAddress != p.ToAddress || rec.AmountLovelace != p.AmountMinor {
			return "", fmt.Errorf("%w: %s was %d lovelace to %s, now %d lovelace to %s",
				ErrConflict, p.WithdrawalID, rec.AmountLovelace, rec.ToAddress, p.AmountMinor, p.ToAddress)
		}
	case errors.Is(err, os.ErrNotExist):
		// Step 3: no local trace. Ask the chain before minting a new intent.
		txID, err := e.searchMetadata(ctx, p.WithdrawalID)
		if err != nil {
			return "", err
		}
		now := e.now().UTC()
		rec = &record{
			WithdrawalID:   p.WithdrawalID,
			Chain:          string(solada.ChainCardano),
			Network:        string(e.cfg.Network),
			ToAddress:      p.ToAddress,
			AmountLovelace: p.AmountMinor,
			MetadataLabel:  e.cfg.MetadataLabel,
			State:          stateIntent,
			CreatedAt:      now,
			UpdatedAt:      now,
		}
		if txID != "" {
			// Someone already paid this id: adopt it, never re-pay.
			rec.State = stateSubmitted
			rec.TxID = txID
			if err := e.store.save(rec); err != nil {
				return "", err
			}
			return txID, nil
		}
		// Step 4: intent on disk before anything can spend money.
		if err := e.store.save(rec); err != nil {
			return "", err
		}
	default:
		return "", err
	}

	if rec.State != stateIntent {
		// Step 2: an earlier attempt exists. Let the chain speak first.
		status, err := e.resolve(ctx, rec)
		if err != nil {
			return "", err
		}
		switch status.State {
		case solada.PayoutFinal, solada.PayoutPending:
			return status.TxID, nil
		default:
			if !rec.State.settled() {
				// The sidecar may have broadcast. Metadata recovery already
				// came up empty inside resolve, but a transaction can sit in
				// the mempool unseen, so wait out the grace before risking a
				// second payment.
				//
				// A record in flight with no attempt timestamp is a record
				// this package did not write. Refuse rather than let a zero
				// time read as "long ago" and wave the retry through.
				if rec.LastAttemptAt.IsZero() {
					return "", fmt.Errorf("%w: %s is in state %s with no attempt time",
						ErrUnresolved, rec.WithdrawalID, rec.State)
				}
				if e.now().Sub(rec.LastAttemptAt) < e.cfg.RecoveryGrace {
					return "", fmt.Errorf("%w: %s (state %s, retry after %s)",
						ErrUnresolved, rec.WithdrawalID, rec.State, e.cfg.RecoveryGrace)
				}
			}
		}
	}

	return e.attempt(ctx, rec)
}

// attempt marks the record as in flight, runs the sidecar as a payout exactly
// once, and records the outcome.
func (e *Executor) attempt(ctx context.Context, rec *record) (string, error) {
	return e.dispatch(ctx, rec, "payout", sidecarRequest{
		Network:           string(e.cfg.Network),
		BlockfrostKey:     e.cfg.BlockfrostKey,
		BlockfrostURL:     e.cfg.BlockfrostURL,
		VaultKeyFile:      e.cfg.VaultKeyFile,
		VaultMnemonicFile: e.cfg.VaultMnemonicFile,
		ToAddress:         rec.ToAddress,
		AmountLovelace:    rec.AmountLovelace,
		WithdrawalID:      rec.WithdrawalID,
		MetadataLabel:     rec.MetadataLabel,
	})
}

// dispatch marks the record in flight, runs the sidecar exactly once with req,
// and records the outcome. It is shared by the payout attempt and the sweep
// attempt: both write the intent in flight before the sidecar runs and read its
// phase back the same way, so the "never twice" rule holds identically for both.
// verb only names the operation in the messages.
func (e *Executor) dispatch(ctx context.Context, rec *record, verb string, req sidecarRequest) (string, error) {
	rec.Attempts++
	rec.State = stateSubmitting
	rec.LastAttemptAt = e.now().UTC()
	rec.UpdatedAt = rec.LastAttemptAt
	rec.LastError = ""
	rec.LastPhase = ""
	if err := e.store.save(rec); err != nil {
		return "", err
	}

	resp, runErr := e.run.run(ctx, req)

	rec.UpdatedAt = e.now().UTC()
	switch {
	case runErr == nil && resp.TxID != "":
		rec.State = stateSubmitted
		rec.TxID = resp.TxID
		if err := e.store.save(rec); err != nil {
			// The transaction happened; losing the record is bad but recoverable
			// through the metadata stamp, so say both things.
			return resp.TxID, fmt.Errorf("cardanosign: %s %s landed as %s but failed to record it: %w", verb, rec.WithdrawalID, resp.TxID, err)
		}
		return resp.TxID, nil
	case runErr == nil:
		// A settled failure: the sidecar proved nothing was broadcast.
		rec.State = stateRejected
		rec.LastError = resp.Error
		rec.LastPhase = resp.Phase
		if err := e.store.save(rec); err != nil {
			return "", err
		}
		return "", fmt.Errorf("cardanosign: %s %s rejected in phase %q: %s", verb, rec.WithdrawalID, resp.Phase, resp.Error)
	default:
		rec.State = stateUnresolved
		rec.LastError = runErr.Error()
		rec.LastPhase = resp.Phase
		if err := e.store.save(rec); err != nil {
			return "", err
		}
		return "", runErr
	}
}

// Status resolves where a payout stands, from the local record and then from
// the chain. It never sends anything.
//
// Cost note for pollers: a payout with a known tx id costs two Blockfrost
// calls (the transaction and the tip). A payout with no tx id runs the
// recovery search instead, which is up to SearchPages calls. Poll the second
// kind slowly: the Blockfrost free tier is the demo's budget.
func (e *Executor) Status(ctx context.Context, withdrawalID string) (solada.PayoutStatus, error) {
	if err := checkID(withdrawalID); err != nil {
		return solada.PayoutStatus{}, err
	}

	lock := e.lockFor(withdrawalID)
	lock.Lock()
	defer lock.Unlock()

	rec, err := e.store.load(withdrawalID)
	if errors.Is(err, os.ErrNotExist) {
		// No local trace at all. The chain is still the authority: the state
		// directory may be younger than the payout.
		txID, err := e.searchMetadata(ctx, withdrawalID)
		if err != nil {
			return solada.PayoutStatus{}, err
		}
		if txID == "" {
			return solada.PayoutStatus{State: solada.PayoutUnknown}, nil
		}
		return e.statusOfTx(ctx, txID)
	}
	if err != nil {
		return solada.PayoutStatus{}, err
	}
	return e.resolve(ctx, rec)
}

// resolve maps one record onto a chain answer, adopting a recovered tx id into
// the record when the metadata search finds one. The caller holds the lock.
func (e *Executor) resolve(ctx context.Context, rec *record) (solada.PayoutStatus, error) {
	if rec.TxID != "" {
		return e.statusOfTx(ctx, rec.TxID)
	}

	// No local tx id. Either the sidecar never ran, or it ran and we lost the
	// answer. The metadata stamp settles it.
	txID, err := e.searchMetadata(ctx, rec.WithdrawalID)
	if err != nil {
		return solada.PayoutStatus{}, err
	}
	if txID != "" {
		rec.TxID = txID
		rec.State = stateSubmitted
		rec.UpdatedAt = e.now().UTC()
		if err := e.store.save(rec); err != nil {
			return solada.PayoutStatus{}, err
		}
		return e.statusOfTx(ctx, txID)
	}

	switch rec.State {
	case stateRejected:
		return solada.PayoutStatus{State: solada.PayoutFailed}, nil
	default:
		// stateIntent, stateSubmitting, stateUnresolved: nothing on chain
		// carries this withdrawal id, and we cannot prove nothing ever will.
		return solada.PayoutStatus{State: solada.PayoutUnknown}, nil
	}
}

// statusOfTx turns a transaction hash into a PayoutState by depth.
func (e *Executor) statusOfTx(ctx context.Context, txID string) (solada.PayoutStatus, error) {
	tx, err := e.bf.Tx(ctx, txID)
	if errors.Is(err, ErrNotFound) {
		// Submitted but not in a block yet, or dropped from the mempool. Both
		// read as pending: the transaction can still land, so the caller must
		// not treat this as permission to pay again.
		return solada.PayoutStatus{State: solada.PayoutPending, TxID: txID}, nil
	}
	if err != nil {
		return solada.PayoutStatus{}, err
	}
	tip, err := e.bf.LatestBlock(ctx)
	if err != nil {
		return solada.PayoutStatus{}, err
	}
	depth := tip.Height - tx.BlockHeight + 1
	if depth >= e.cfg.FinalDepth {
		return solada.PayoutStatus{State: solada.PayoutFinal, TxID: txID}, nil
	}
	return solada.PayoutStatus{State: solada.PayoutPending, TxID: txID}, nil
}

// metadataPayload is the value the sidecar writes under the label.
type metadataPayload struct {
	Version int    `json:"v"`
	WID     string `json:"wid"`
}

// searchMetadata pages the label's transaction list newest first, looking for
// the withdrawal id. This is the recovery path: it is what stands between a
// crash mid sidecar and a second payment.
func (e *Executor) searchMetadata(ctx context.Context, withdrawalID string) (string, error) {
	for page := 1; page <= e.cfg.SearchPages; page++ {
		entries, err := e.bf.MetadataByLabel(ctx, e.cfg.MetadataLabel, page, metadataPageSize, "desc")
		if err != nil {
			return "", err
		}
		for _, entry := range entries {
			var payload metadataPayload
			if err := json.Unmarshal(entry.JSON, &payload); err != nil {
				// Someone else's shape under our label. Skip it.
				continue
			}
			if payload.WID == withdrawalID {
				return entry.TxHash, nil
			}
		}
		if len(entries) < metadataPageSize {
			return "", nil
		}
	}
	// The search ran out of pages without a hit. Refusing to answer "no" here
	// is the safe reading: reporting "not paid" on a truncated search is
	// exactly how a double payment happens.
	return "", fmt.Errorf("cardanosign: metadata search for %s exhausted %d pages under label %s without a verdict",
		withdrawalID, e.cfg.SearchPages, e.cfg.MetadataLabel)
}

// ValidatePayoutAddress checks a destination address the way Send will, so a
// caller can refuse a bad address at swap creation, the earliest honest point,
// instead of after a deposit has been taken. It returns ErrScriptAddress for a
// script payment credential (the case that would lock funds), and a plain error
// for a malformed address or one on the wrong network. The orchestrator finds
// this method by interface assertion on the payout chain's Executor.
func (e *Executor) ValidatePayoutAddress(addr string) error {
	hrp, _, err := bech32Decode(addr)
	if err != nil {
		return fmt.Errorf("cardanosign: destination address %q: %w", addr, err)
	}
	if hrp != e.cfg.Network.addressHRP() {
		return fmt.Errorf("cardanosign: destination address %q is %q, want %q on %s",
			addr, hrp, e.cfg.Network.addressHRP(), e.cfg.Network)
	}
	return EnsurePayable(addr)
}

func (e *Executor) validate(p solada.Payout) error {
	if p.Chain != "" && p.Chain != solada.ChainCardano {
		return fmt.Errorf("cardanosign: payout is for chain %q, not %q", p.Chain, solada.ChainCardano)
	}
	if err := checkID(p.WithdrawalID); err != nil {
		return err
	}
	if p.ToAddress == "" {
		return errors.New("cardanosign: payout needs a destination address")
	}
	// The address gate, shared with the creation-time check, so no send path can
	// reach a malformed, wrong-network, or script address.
	if err := e.ValidatePayoutAddress(p.ToAddress); err != nil {
		return err
	}
	if p.AmountMinor <= 0 {
		return fmt.Errorf("cardanosign: payout amount %d must be positive", p.AmountMinor)
	}
	if p.AmountMinor > maxSidecarAmount {
		return fmt.Errorf("cardanosign: payout amount %d exceeds the sidecar limit of %d lovelace", p.AmountMinor, maxSidecarAmount)
	}
	return nil
}
