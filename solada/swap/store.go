package swap

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/clobberhq/clobber/solada"
)

// storeVersion is stamped on the file so a future format change can be told
// from a corrupt one.
const storeVersion = 1

// File is the whole of soladad's durable state: the swaps and one chain cursor
// per chain. Swap volume on a testnet demo is tiny and the box it runs on is
// 1 GiB, so this is a JSON file written by atomic rename, not a database.
type File struct {
	Version int              `json:"version"`
	Swaps   map[string]*Swap `json:"swaps"`
	// Cursors holds each chain's opaque watcher position, base64 encoded
	// because a cursor is bytes and JSON is text.
	Cursors map[string]string `json:"cursors"`
	// Generation is the demo reset marker: a daemon started with a different
	// one drops whatever was in flight, per the daily reset in the plan.
	Generation string `json:"generation,omitempty"`
}

// Store is the state file plus the index that makes a deposit address resolve
// to its swap in one lookup. Every mutation is written through to disk before
// it is visible, which is what makes a transition durable before the action it
// triggers runs.
type Store struct {
	path string

	mu     sync.Mutex
	file   File
	byAddr map[string]string // deposit address -> swap id
}

// Open loads the state file, or starts an empty one when the file does not
// exist yet. A file that exists and will not parse is an error: silently
// starting empty would mean silently abandoning in-flight swaps.
func Open(path string) (*Store, error) {
	s := &Store{
		path:   path,
		file:   File{Version: storeVersion, Swaps: map[string]*Swap{}, Cursors: map[string]string{}},
		byAddr: map[string]string{},
	}
	raw, err := os.ReadFile(path)
	switch {
	case os.IsNotExist(err):
		return s, nil
	case err != nil:
		return nil, fmt.Errorf("swap: reading state %s: %w", path, err)
	}
	var f File
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("swap: parsing state %s: %w", path, err)
	}
	if f.Swaps == nil {
		f.Swaps = map[string]*Swap{}
	}
	if f.Cursors == nil {
		f.Cursors = map[string]string{}
	}
	if f.Version == 0 {
		f.Version = storeVersion
	}
	s.file = f
	s.reindex()
	return s, nil
}

func (s *Store) reindex() {
	s.byAddr = make(map[string]string, len(s.file.Swaps))
	for id, sw := range s.file.Swaps {
		if sw.DepositAddress != "" {
			s.byAddr[addrKey(sw.DepositChain, sw.DepositAddress)] = id
		}
	}
}

func addrKey(chain solada.Chain, addr string) string { return string(chain) + "/" + addr }

// Mutate runs fn against the state and persists the result before returning.
// The file is written first and the caller acts second, always: that ordering
// is the reason a crash cannot lose a transition. An error from fn leaves the
// file untouched, and a failed write leaves the in-memory state rolled back.
func (s *Store) Mutate(fn func(*File) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	before, err := json.Marshal(s.file)
	if err != nil {
		return fmt.Errorf("swap: snapshotting state: %w", err)
	}
	if err := fn(&s.file); err != nil {
		var rollback File
		if uerr := json.Unmarshal(before, &rollback); uerr == nil {
			s.file = rollback
			s.reindex()
		}
		return err
	}
	if err := s.persist(); err != nil {
		var rollback File
		if uerr := json.Unmarshal(before, &rollback); uerr == nil {
			s.file = rollback
			s.reindex()
		}
		return err
	}
	s.reindex()
	return nil
}

// persist writes the file by atomic rename: a temporary file in the same
// directory, fsynced, renamed over the target, and the directory fsynced after,
// so a crash leaves either the old file or the new one and never a half one.
func (s *Store) persist() error {
	s.file.Version = storeVersion
	raw, err := json.MarshalIndent(s.file, "", "  ")
	if err != nil {
		return fmt.Errorf("swap: encoding state: %w", err)
	}
	raw = append(raw, '\n')
	dir := filepath.Dir(s.path)
	tmp, err := os.CreateTemp(dir, ".soladad-state-*")
	if err != nil {
		return fmt.Errorf("swap: creating temp state in %s: %w", dir, err)
	}
	name := tmp.Name()
	defer os.Remove(name) // a no-op once the rename succeeded
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return fmt.Errorf("swap: writing temp state: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("swap: syncing temp state: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("swap: closing temp state: %w", err)
	}
	if err := os.Chmod(name, 0o600); err != nil {
		return fmt.Errorf("swap: chmod temp state: %w", err)
	}
	if err := os.Rename(name, s.path); err != nil {
		return fmt.Errorf("swap: renaming state into place: %w", err)
	}
	if d, err := os.Open(dir); err == nil {
		// Best effort: the rename is already durable on the filesystems this
		// runs on, and a directory that will not open is not a reason to fail
		// a swap.
		_ = d.Sync()
		d.Close()
	}
	return nil
}

// Remove deletes one swap from the state and persists the smaller file. It is
// idempotent: removing a swap that is not there is not an error, which is what
// lets the retention sweep run twice and resume after a crash without failing.
func (s *Store) Remove(id string) error {
	return s.Mutate(func(f *File) error {
		delete(f.Swaps, id)
		return nil
	})
}

// Get returns a copy of one swap. Callers get a copy on purpose: the only way
// to change a swap is through Mutate, which writes the change to disk.
func (s *Store) Get(id string) (Swap, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sw, ok := s.file.Swaps[id]
	if !ok {
		return Swap{}, false
	}
	return *sw, true
}

// SwapAt resolves a deposit address to its swap.
func (s *Store) SwapAt(chain solada.Chain, addr string) (Swap, bool) {
	s.mu.Lock()
	id, ok := s.byAddr[addrKey(chain, addr)]
	s.mu.Unlock()
	if !ok {
		return Swap{}, false
	}
	return s.Get(id)
}

// List returns a copy of every swap, in no particular order.
func (s *Store) List() []Swap {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Swap, 0, len(s.file.Swaps))
	for _, sw := range s.file.Swaps {
		out = append(out, *sw)
	}
	return out
}

// Cursor returns a chain's stored watcher position.
func (s *Store) Cursor(chain solada.Chain) solada.Cursor {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, ok := s.file.Cursors[string(chain)]
	if !ok || raw == "" {
		return nil
	}
	b, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return nil
	}
	return solada.Cursor(b)
}

// SetCursor stores a chain's watcher position. It is written after the deposits
// that came with it, never before: re-polling a position already consumed costs
// one duplicate the caller dedupes away, while skipping one loses a deposit.
func (s *Store) SetCursor(chain solada.Chain, cur solada.Cursor) error {
	return s.Mutate(func(f *File) error {
		f.Cursors[string(chain)] = base64.StdEncoding.EncodeToString(cur)
		return nil
	})
}

// Generation returns the demo generation the file was last written with.
func (s *Store) Generation() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.file.Generation
}

// Path is where the state lives, for logs and tests.
func (s *Store) Path() string { return s.path }
