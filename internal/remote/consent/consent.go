// Package consent keeps what the user has agreed to on each SSH machine of a
// profile. The agreements are separate, and none implies another:
//
//   - Relay: Lunar may install its relay on the machine, start it and upgrade it.
//   - Board: agents on the machine may use this profile's whole board, through
//     access that Lunar delegates to them. Without it nothing is launched there.
//
// Neither covers changes to the runtimes on the machine, such as installing or
// updating Claude Code. There is no agreement to those here.
//
// Each is for one profile installation, machine record and verified remote
// identity. They are in a file of the data root, ssh/consent.json, and not in a
// database, since a profile transfer copies the databases: a copied profile has
// to ask again. So does a copy of the whole folder, which is told by the
// folder's inode.
//
// The file is read each time, so a revocation by one process of a data root
// holds for the others. One that cannot be understood grants nothing.
package consent

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/remote/deploy"
)

const version = 1

// Board is the user's trust in the account on a machine, and so in all agents
// there, with the board.
type Board struct {
	// ID tells this trust from any given before or after it. Put sets it. A
	// session keeps the trust that it was started with: once that was taken back,
	// trusting the machine again is not for that session.
	ID        string        `json:"id"`
	Remote    deploy.Remote `json:"remote"`
	GrantedAt time.Time     `json:"grantedAt"`
}

// Record is what the user agreed to on one machine.
type Record struct {
	Relay deploy.Grant `json:"relay"`
	Board *Board       `json:"board,omitempty"`
	// Uninstall is "pending" while the outcome may be unknown and "done"
	// once the original namespace has been removed. Neither grants access.
	Uninstall string `json:"uninstall,omitempty"`
}

// Trusted reports whether agents on the machine may use the board: trust given
// to the same machine and account as the relay is.
func (r Record) Trusted() bool {
	return r.Uninstall == "" && r.Board != nil && r.Board.ID != "" && !r.Board.GrantedAt.IsZero() && r.Board.Remote == r.Relay.Remote
}

type file struct {
	Version      int               `json:"version"`
	Installation string            `json:"installation"`
	Root         uint64            `json:"root"`
	Machines     map[string]Record `json:"machines"`
}

// Store is the agreements of one data root. It is safe for concurrent use, also
// by several processes.
type Store struct {
	dir          string
	installation string
	inode        uint64
}

// Open returns the store of the data root with that installation ID. It creates
// nothing until something is agreed to.
func Open(root, installation string) (*Store, error) {
	info, err := os.Stat(root)
	if err != nil {
		return nil, fmt.Errorf("SSH consent: %w", err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || installation == "" {
		return nil, errors.New("SSH consent: the data root has no identity")
	}
	return &Store{dir: filepath.Join(root, "ssh"), installation: installation, inode: uint64(st.Ino)}, nil
}

func (s *Store) path() string { return filepath.Join(s.dir, "consent.json") }

func (s *Store) read() (file, error) {
	empty := file{Version: version, Installation: s.installation, Root: s.inode, Machines: map[string]Record{}}
	b, err := os.ReadFile(s.path())
	if errors.Is(err, fs.ErrNotExist) {
		return empty, nil
	}
	if err != nil {
		return empty, fmt.Errorf("SSH consent: %w", err)
	}
	var f file
	if json.Unmarshal(b, &f) != nil || f.Version != version || f.Installation != s.installation || f.Root != s.inode || f.Machines == nil {
		return empty, nil
	}
	for id, r := range f.Machines {
		if r.Relay.Installation != s.installation || r.Relay.Machine != id || r.Relay.GrantedAt.IsZero() {
			delete(f.Machines, id)
		}
	}
	return f, nil
}

// Get returns what was agreed to on the machine, if anything.
func (s *Store) Get(machine string) (Record, bool, error) {
	f, err := s.read()
	r, ok := f.Machines[machine]
	return r, ok, err
}

// Put replaces what was agreed to on the machine that r.Relay is for. Trust with
// the board is a new one each time.
func (s *Store) Put(r Record) error {
	if r.Relay.Installation != s.installation || r.Relay.Machine == "" || r.Relay.GrantedAt.IsZero() {
		return errors.New("SSH consent: the agreement is not for this profile")
	}
	if r.Board != nil {
		b := *r.Board
		b.ID = rand.Text()
		r.Board = &b
	}
	var blocked bool
	err := s.update(func(m map[string]Record) bool {
		blocked = m[r.Relay.Machine].Uninstall == "pending"
		if blocked {
			return false
		}
		m[r.Relay.Machine] = r
		return true
	})
	if blocked {
		return ErrMaintenance
	}
	return err
}

// RevokeBoard takes back the trust in the machine with the board.
func (s *Store) RevokeBoard(machine string) error {
	return s.update(func(m map[string]Record) bool {
		r, ok := m[machine]
		if !ok || r.Board == nil {
			return false
		}
		r.Board = nil
		m[machine] = r
		return true
	})
}

// Revoke takes back everything agreed to on the machine.
func (s *Store) Revoke(machine string) error {
	return s.update(func(m map[string]Record) bool {
		_, ok := m[machine]
		delete(m, machine)
		return ok
	})
}

// update changes the file as a whole, under a lock against other processes.
func (s *Store) update(change func(map[string]Record) bool) error {
	fail := func(err error) error { return fmt.Errorf("SSH consent: %w", err) }
	if err := os.Mkdir(s.dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return fail(err)
	}
	lock, err := os.OpenFile(filepath.Join(s.dir, "consent.lock"), os.O_RDWR|os.O_CREATE|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return fail(err)
	}
	defer lock.Close()
	for {
		if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		return fail(err)
	}
	f, err := s.read()
	if err != nil {
		return err
	}
	if !change(f.Machines) {
		return nil
	}
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return fail(err)
	}
	tmp, err := os.CreateTemp(s.dir, "consent-*.tmp") // mode 0600
	if err != nil {
		return fail(err)
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(b)
	if err == nil {
		err = tmp.Sync()
	}
	if err = errors.Join(err, tmp.Close()); err != nil {
		return fail(err)
	}
	if err := os.Rename(tmp.Name(), s.path()); err != nil {
		return fail(err)
	}
	return nil
}

var ErrMaintenance = errors.New("SSH machine maintenance is in progress")

// LockManagement serializes reservations and local machine maintenance
// across processes using this profile's data root.
func (s *Store) LockManagement(machine string, exclusive bool) (func(), error) {
	if err := remote.ValidID(machine); err != nil {
		return nil, err
	}
	if err := os.Mkdir(s.dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(s.dir, "management-"+machine+".lock"), os.O_RDWR|os.O_CREATE|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, err
	}
	kind := syscall.LOCK_SH
	if exclusive {
		kind = syscall.LOCK_EX
	}
	if err := syscall.Flock(int(f.Fd()), kind|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrMaintenance
		}
		return nil, err
	}
	return func() { f.Close() }, nil
}

// SetUninstall changes the availability of the exact saved agreement.
func (s *Store) SetUninstall(grant deploy.Grant, state string) error {
	var changed bool
	err := s.update(func(m map[string]Record) bool {
		r, ok := m[grant.Machine]
		if !ok || r.Relay != grant {
			return false
		}
		r.Uninstall = state
		if state == "done" {
			r.Board = nil
		}
		m[grant.Machine] = r
		changed = true
		return true
	})
	if err == nil && !changed {
		return ErrMaintenance
	}
	return err
}
