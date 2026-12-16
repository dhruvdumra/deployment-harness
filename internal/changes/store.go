package changes

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

// ErrNotFound is returned for an unknown change ID.
var ErrNotFound = errors.New("change not found")

// Store keeps one JSON file per change in a directory shared by the MCP
// server and devops-approve. Writes are atomic (temp file + rename) and every
// read-modify-write holds an exclusive lock on the directory, so the two
// processes can't interleave a transition.
type Store struct {
	dir string
	mu  sync.Mutex // serializes this process; the file lock covers others
}

// OpenStore creates dir if needed (owner-only) and checks it is writable.
func OpenStore(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("change store: %w", err)
	}
	f, err := os.CreateTemp(dir, ".probe-*")
	if err != nil {
		return nil, fmt.Errorf("change store %s is not writable: %w", dir, err)
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return &Store{dir: dir}, nil
}

// Dir returns the store's directory.
func (s *Store) Dir() string { return s.dir }

func (s *Store) path(id string) string { return filepath.Join(s.dir, id+".json") }

func (s *Store) lock() (func(), error) {
	s.mu.Lock()
	unlock, err := lockFile(filepath.Join(s.dir, ".lock"))
	if err != nil {
		s.mu.Unlock()
		return nil, fmt.Errorf("locking the change store: %w", err)
	}
	return func() {
		unlock()
		s.mu.Unlock()
	}, nil
}

// Create writes a new change. It fails if the ID is already taken.
func (s *Store) Create(c *Change) error {
	if !ValidID(c.ID) {
		return fmt.Errorf("invalid change id %q", c.ID)
	}
	unlock, err := s.lock()
	if err != nil {
		return err
	}
	defer unlock()
	if _, err := os.Stat(s.path(c.ID)); err == nil {
		return fmt.Errorf("change %s already exists", c.ID)
	}
	return s.write(c)
}

// Get reads one change.
func (s *Store) Get(id string) (*Change, error) {
	if !ValidID(id) {
		return nil, fmt.Errorf("%w: %q is not a change id (they look like chg_k7d2mq4x)", ErrNotFound, id)
	}
	var data []byte
	err := retryBusy(func() (err error) {
		data, err = os.ReadFile(s.path(id))
		return err
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	if err != nil {
		return nil, err
	}
	var c Change
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, &IntegrityError{ID: id, Problem: "the record is not valid JSON: " + err.Error()}
	}
	if c.ID != id {
		return nil, &IntegrityError{ID: id, Problem: fmt.Sprintf("the record's id is %q", c.ID)}
	}
	return &c, nil
}

// Update applies fn to a change under the store lock and saves the result.
// If fn returns an error nothing is written, and the change is returned as
// it was read along with the error.
func (s *Store) Update(id string, fn func(*Change) error) (*Change, error) {
	unlock, err := s.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	c, err := s.Get(id)
	if err != nil {
		return nil, err
	}
	before := *c
	if err := fn(c); err != nil {
		return &before, err
	}
	if err := s.write(c); err != nil {
		return &before, fmt.Errorf("saving change %s: %w", id, err)
	}
	return c, nil
}

// List returns every change, newest first. A record that can't be read is
// listed with status invalid rather than hidden.
func (s *Store) List() ([]*Change, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, fmt.Errorf("listing changes: %w", err)
	}
	var out []*Change
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || !ValidID(id) || e.IsDir() {
			continue
		}
		c, err := s.Get(id)
		if err != nil {
			c = &Change{ID: id, Status: StatusInvalid, Error: err.Error()}
		}
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b *Change) int {
		return cmp.Or(b.CreatedAt.Compare(a.CreatedAt), strings.Compare(a.ID, b.ID))
	})
	return out, nil
}

func (s *Store) write(c *Change) error {
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(s.path(c.ID), append(data, '\n'))
}

// writeAtomic replaces path with data so readers see the old or the new
// content, never a partial write.
func writeAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }() // no-op once renamed
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := retryBusy(func() error { return os.Rename(tmp, path) }); err != nil {
		return err
	}
	syncDir(dir)
	return nil
}

// retryBusy runs op again, for up to about a second, while Windows reports
// the file busy: there a record can't be opened while another process
// replaces it, nor replaced while another process has it open, and the MCP
// server and devops-approve do both at the same time. Elsewhere it runs op
// once.
func retryBusy(op func() error) error {
	err := op()
	for i := 0; i < 50 && err != nil && fileBusy(err); i++ {
		time.Sleep(20 * time.Millisecond)
		err = op()
	}
	return err
}

func fileBusy(err error) bool {
	const (
		errorAccessDenied     = syscall.Errno(5)
		errorSharingViolation = syscall.Errno(32)
		errorLockViolation    = syscall.Errno(33)
	)
	return runtime.GOOS == "windows" &&
		(errors.Is(err, errorAccessDenied) || errors.Is(err, errorSharingViolation) || errors.Is(err, errorLockViolation))
}
