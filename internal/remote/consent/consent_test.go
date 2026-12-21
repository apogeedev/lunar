package consent

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/remote/deploy"
	"github.com/apogeedev/lunar/internal/remote/openssh"
)

func open(t *testing.T, root, installation string) *Store {
	t.Helper()
	s, err := Open(root, installation)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func record(installation, machine, host string) Record {
	r := deploy.Remote{Route: openssh.Route{User: "me", Host: host, Port: 22}, UID: "1000", Home: "/home/me", Digest: "d"}
	return Record{
		Relay: deploy.Grant{Installation: installation, Machine: machine, Destination: "lab", Remote: r, GrantedAt: time.Unix(1, 0).UTC()},
		Board: &Board{Remote: r, GrantedAt: time.Unix(1, 0).UTC()},
	}
}

func get(t *testing.T, s *Store, machine string) (Record, bool) {
	t.Helper()
	r, ok, err := s.Get(machine)
	if err != nil {
		t.Fatal(err)
	}
	return r, ok
}

func TestConsentIsSeparateAndRevocable(t *testing.T) {
	root := t.TempDir()
	s := open(t, root, "ione")
	if _, ok := get(t, s, "m1"); ok {
		t.Fatal("consent out of nothing")
	}
	if err := s.Revoke("m1"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"m1", "m2"} {
		if err := s.Put(record("ione", id, "a")); err != nil {
			t.Fatal(err)
		}
	}
	if info, err := os.Stat(s.path()); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, %v", info.Mode(), err)
	}
	// Another process of the same root sees the revocation at once.
	if err := open(t, root, "ione").RevokeBoard("m1"); err != nil {
		t.Fatal(err)
	}
	if r, ok := get(t, s, "m1"); !ok || r.Trusted() {
		t.Errorf("after revoking the board: %+v, %v", r, ok)
	}
	if r, ok := get(t, s, "m2"); !ok || !r.Trusted() {
		t.Errorf("the other machine: %+v, %v", r, ok)
	}
	if err := s.Revoke("m2"); err != nil {
		t.Fatal(err)
	}
	if _, ok := get(t, s, "m2"); ok {
		t.Error("revoked consent remains")
	}
	if s.Put(record("itwo", "m1", "a")) == nil {
		t.Error("took another profile's consent")
	}
}

func TestTrustGivenAgainIsAnother(t *testing.T) {
	s := open(t, t.TempDir(), "ione")
	seen := map[string]bool{}
	for _, revoke := range []func(string) error{s.RevokeBoard, s.Revoke, s.Revoke} {
		// The same agreement in every other way, its time included.
		if err := s.Put(record("ione", "m1", "a")); err != nil {
			t.Fatal(err)
		}
		r, _ := get(t, s, "m1")
		if again, _ := get(t, s, "m1"); !r.Trusted() || again.Board.ID != r.Board.ID || seen[r.Board.ID] {
			t.Fatalf("trust %+v after %v", r.Board, seen)
		}
		seen[r.Board.ID] = true
		if err := revoke("m1"); err != nil {
			t.Fatal(err)
		}
	}
	// One without an ID cannot be told from another.
	r := record("ione", "m1", "a")
	if r.Trusted() {
		t.Error("trust without an ID holds")
	}
}

func TestBoardTrustIsForOneIdentity(t *testing.T) {
	r := record("ione", "m1", "a")
	r.Board.ID = "trust1"
	if !r.Trusted() {
		t.Error("no trust")
	}
	r.Relay.Remote.Host = "b"
	if r.Trusted() {
		t.Error("trust carried over to another machine")
	}
}

func TestCopiesAskAgain(t *testing.T) {
	root := t.TempDir()
	s := open(t, root, "ione")
	if err := s.Put(record("ione", "m1", "a")); err != nil {
		t.Fatal(err)
	}
	// The same folder under another installation, as after a transfer.
	if _, ok := get(t, open(t, root, "itwo"), "m1"); ok {
		t.Error("another installation has the consent")
	}
	// The whole folder copied by hand, installation and all.
	copied := t.TempDir()
	if err := os.CopyFS(filepath.Join(copied, "ssh"), os.DirFS(filepath.Join(root, "ssh"))); err != nil {
		t.Fatal(err)
	}
	if _, ok := get(t, open(t, copied, "ione"), "m1"); ok {
		t.Error("a copied folder has the consent")
	}
	// A moved one is the same.
	moved := filepath.Join(t.TempDir(), "moved")
	if err := os.Rename(root, moved); err != nil {
		t.Fatal(err)
	}
	if _, ok := get(t, open(t, moved, "ione"), "m1"); !ok {
		t.Error("a moved folder lost the consent")
	}
}

func TestDamagedFileGrantsNothing(t *testing.T) {
	s := open(t, t.TempDir(), "ione")
	if err := s.Put(record("ione", "m1", "a")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.path(), []byte(`{"version":1,"mach`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := get(t, s, "m1"); ok {
		t.Error("a damaged file grants")
	}
	if err := s.Put(record("ione", "m1", "a")); err != nil {
		t.Fatal(err)
	}
	if _, ok := get(t, s, "m1"); !ok {
		t.Error("the file stayed damaged")
	}
}
