package cardanosign

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// attemptState is what the local record knows about the last sidecar call. It
// is deliberately not solada.PayoutState: this is "what did we do", while
// PayoutState is "what does the chain say". Send needs both.
type attemptState string

const (
	// stateIntent: the record was written and the sidecar was NOT started.
	// A crash here cannot have paid anything, so a retry is free.
	stateIntent attemptState = "intent"
	// stateSubmitting: the sidecar was started and has not answered. A crash
	// here may or may not have paid: metadata recovery decides.
	stateSubmitting attemptState = "submitting"
	// stateSubmitted: the sidecar returned a transaction id.
	stateSubmitted attemptState = "submitted"
	// stateRejected: the sidecar failed BEFORE handing the transaction to the
	// network (build, sign, wallet, input, load). Nothing was paid.
	stateRejected attemptState = "rejected"
	// stateUnresolved: the sidecar failed at or after submit, hung, was
	// killed, or produced output we could not read. Outcome unknown.
	stateUnresolved attemptState = "unresolved"
)

// settled reports whether this attempt state proves nothing reached the
// network, which is the only case where a fresh attempt is free of doubt.
func (s attemptState) settled() bool {
	return s == stateIntent || s == stateRejected
}

// record is the local intent for one withdrawal id, one JSON file in the state
// directory. It is written before the sidecar runs and updated after.
type record struct {
	WithdrawalID string `json:"withdrawal_id"`
	Chain        string `json:"chain"`
	Network      string `json:"network"`
	// Kind is "payout" (the default when absent, for records written before
	// sweeps existed) or "sweep". Both share this record and the same
	// intent-then-recover idempotency; Kind only keeps them auditable and apart.
	Kind           string       `json:"kind,omitempty"`
	ToAddress      string       `json:"to_address"`
	AmountLovelace int64        `json:"amount_lovelace"`
	MetadataLabel  string       `json:"metadata_label"`
	State          attemptState `json:"state"`
	TxID           string       `json:"tx_id,omitempty"`
	Attempts       int          `json:"attempts"`
	LastError      string       `json:"last_error,omitempty"`
	LastPhase      string       `json:"last_phase,omitempty"`
	CreatedAt      time.Time    `json:"created_at"`
	UpdatedAt      time.Time    `json:"updated_at"`
	LastAttemptAt  time.Time    `json:"last_attempt_at,omitempty"`
}

// recordStore is the state directory: one file per withdrawal id, written with
// the temp plus rename dance so a torn write can never be read back.
type recordStore struct {
	dir string
}

func newRecordStore(dir string) (*recordStore, error) {
	if dir == "" {
		return nil, errors.New("cardanosign: state directory is required")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("cardanosign: state directory: %w", err)
	}
	return &recordStore{dir: dir}, nil
}

func (s *recordStore) path(withdrawalID string) (string, error) {
	if err := checkID(withdrawalID); err != nil {
		return "", err
	}
	return filepath.Join(s.dir, withdrawalID+".json"), nil
}

// load returns the record for a withdrawal id, or os.ErrNotExist.
func (s *recordStore) load(withdrawalID string) (*record, error) {
	path, err := s.path(withdrawalID)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var rec record
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, fmt.Errorf("cardanosign: state file %s: %w", path, err)
	}
	return &rec, nil
}

// save writes the record durably: temp file, fsync, rename, fsync directory.
func (s *recordStore) save(rec *record) error {
	path, err := s.path(rec.WithdrawalID)
	if err != nil {
		return err
	}
	raw, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return fmt.Errorf("cardanosign: encode state: %w", err)
	}
	raw = append(raw, '\n')

	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("cardanosign: temp state file: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("cardanosign: chmod state file: %w", err)
	}
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return fmt.Errorf("cardanosign: write state file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("cardanosign: sync state file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("cardanosign: close state file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("cardanosign: rename state file: %w", err)
	}
	return syncDir(dir)
}
