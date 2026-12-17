package blob

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// FS is the Store over a directory: the shadow copy of a cell's journal on a volume of the same
// box that outlives the instance (CLO-190). Same keys, same semantics and the same errors as
// S3 and Mem, on a filesystem that has to be readable by a different machine after this one
// dies, which is why every write is a temp file, an fsync, a rename over the key, and an fsync
// of the directory: a crash between any two of those leaves either the old object or the new
// one, never a torn one.
//
// An ETag here names a version of the file (inode, size, modification time), not a hash of its
// content: PutIfMatch needs to know the object it read is the one it is replacing, and a rename
// always lands a new inode, so a rewrite always changes the tag. Listing hashes nothing, which
// is what keeps a restore's listing of a day of chunks cheap.
//
// There is no object lock on a filesystem, so SetRetention reports an error, as the interface
// allows; the shadow's shipper never asks for one.
type FS struct {
	root string
	// mu serialises the conditional writes (PutIfAbsent, PutIfMatch): the check and the rename
	// have to be one step against this process. Plain Puts are atomic by rename on their own.
	mu sync.Mutex
}

// tmpPrefix marks the temp files a Put writes before its rename; a listing skips them, and a
// crash leaves at most one per directory to be swept by the next Put's rename of the same key.
const tmpPrefix = ".put-"

// NewFS opens (creating if needed) the directory a store lives in.
func NewFS(root string) (*FS, error) {
	if root == "" {
		return nil, errors.New("blob: fs store needs a directory")
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	return &FS{root: abs}, nil
}

// Root is the directory the store lives in, for the operator's log.
func (f *FS) Root() string { return f.root }

// path maps a key to a file under root. Keys are plain slash paths; anything that could climb
// out of the root is refused, because the shadow directory is a mount and nothing else.
func (f *FS) path(key string) (string, error) {
	if key == "" || strings.HasPrefix(key, "/") {
		return "", fmt.Errorf("blob: bad key %q", key)
	}
	for _, el := range strings.Split(key, "/") {
		if el == "" || el == "." || el == ".." {
			return "", fmt.Errorf("blob: bad key %q", key)
		}
	}
	return filepath.Join(f.root, filepath.FromSlash(key)), nil
}

func fsETag(info fs.FileInfo) string {
	var ino uint64
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		ino = uint64(st.Ino)
	}
	return fmt.Sprintf(`"%x-%x-%x"`, ino, info.Size(), info.ModTime().UnixNano())
}

// writeAtomic lands data at p so that a reader, or a machine that mounts this volume after a
// crash, sees either the previous object or the whole new one.
func writeAtomic(p string, data []byte) error {
	dir := filepath.Dir(p)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, tmpPrefix+"*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	fail := func(err error) error {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		return fail(err)
	}
	if err := tmp.Sync(); err != nil {
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return err
	}
	if err := os.Rename(name, p); err != nil {
		os.Remove(name)
		return err
	}
	// The rename is durable only once the directory is: this is the fsync a crash test finds.
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func (f *FS) Put(ctx context.Context, key string, data []byte) error {
	p, err := f.path(key)
	if err != nil {
		return err
	}
	return writeAtomic(p, data)
}

func (f *FS) Get(ctx context.Context, key string) ([]byte, error) {
	p, err := f.path(key)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return data, nil
}

func (f *FS) GetRange(ctx context.Context, key string, off, n int64) ([]byte, error) {
	p, err := f.path(key)
	if err != nil {
		return nil, err
	}
	fh, err := os.Open(p)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	defer fh.Close()
	if n <= 0 {
		return []byte{}, nil
	}
	buf := make([]byte, n)
	got, err := fh.ReadAt(buf, off)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return buf[:got], nil
}

// List walks the deepest directory the prefix names and keeps the keys under the prefix: a
// prefix that ends in a slash lists a directory, a prefix that names an object lists that one
// object, the S3 shape either way. Lexical order, however many files that takes.
func (f *FS) List(ctx context.Context, prefix string) ([]Object, error) {
	if strings.Contains(prefix, "..") {
		return nil, fmt.Errorf("blob: bad prefix %q", prefix)
	}
	dir := prefix
	if i := strings.LastIndex(prefix, "/"); i >= 0 {
		dir = prefix[:i]
	} else {
		dir = ""
	}
	base := filepath.Join(f.root, filepath.FromSlash(dir))
	var out []Object
	err := filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return fs.SkipAll
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		if strings.HasPrefix(d.Name(), tmpPrefix) {
			return nil
		}
		rel, rerr := filepath.Rel(f.root, p)
		if rerr != nil {
			return rerr
		}
		key := filepath.ToSlash(rel)
		if !strings.HasPrefix(key, prefix) {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			if os.IsNotExist(ierr) {
				return nil // deleted between the walk and the stat: not there, not an error
			}
			return ierr
		}
		out = append(out, Object{Key: key, Size: info.Size(), ETag: fsETag(info)})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

// Delete removes the object and then any directory the removal left empty, up to the root, so
// a pruned segment's chunk directory does not linger.
func (f *FS) Delete(ctx context.Context, key string) error {
	p, err := f.path(key)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return err
	}
	for dir := filepath.Dir(p); dir != f.root && strings.HasPrefix(dir, f.root); dir = filepath.Dir(dir) {
		if os.Remove(dir) != nil {
			break // not empty, or gone: either way the walk up stops here
		}
	}
	return nil
}

func (f *FS) PutIfAbsent(ctx context.Context, key string, data []byte) (string, error) {
	p, err := f.path(key)
	if err != nil {
		return "", err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := os.Stat(p); err == nil {
		return "", ErrPrecondition
	} else if !os.IsNotExist(err) {
		return "", err
	}
	if err := writeAtomic(p, data); err != nil {
		return "", err
	}
	info, err := os.Stat(p)
	if err != nil {
		return "", err
	}
	return fsETag(info), nil
}

func (f *FS) PutIfMatch(ctx context.Context, key string, data []byte, etag string) (string, error) {
	p, err := f.path(key)
	if err != nil {
		return "", err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	info, err := os.Stat(p)
	if err != nil {
		if os.IsNotExist(err) {
			return "", ErrNotFound
		}
		return "", err
	}
	if fsETag(info) != etag {
		return "", ErrPrecondition
	}
	if err := writeAtomic(p, data); err != nil {
		return "", err
	}
	info, err = os.Stat(p)
	if err != nil {
		return "", err
	}
	return fsETag(info), nil
}

// SetRetention has no filesystem equivalent. The error is the interface's documented answer
// for a backend without object lock; the caller decides whether that matters, and the shadow's
// shipper never asks.
func (f *FS) SetRetention(ctx context.Context, key string, until time.Time) error {
	return fmt.Errorf("blob: the fs store at %s has no object lock", f.root)
}
