package journal

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/remote"
)

func TestNotesAndCopies(t *testing.T) {
	path, free := filepath.Join(t.TempDir(), "j.db"), uint64(1<<40)
	opts := Options{FreeSpace: func(string) (uint64, error) { return free, nil }}
	open := func() *Journal {
		j, err := Open(t.Context(), path, opts)
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	a, b := remote.RunRef{Run: "a", Generation: 1}, remote.RunRef{Run: "b", Generation: 1}
	j := open()
	for _, op := range []string{"z", "y", "x"} {
		check(j.QueueNote(t.Context(), a, Note{Operation: op, Data: []byte("same")}))
	}
	check(j.QueueNote(t.Context(), b, Note{Operation: "w", Data: []byte("same")}))
	if j.QueueNote(t.Context(), b, Note{Operation: "z", Data: []byte("same")}) == nil {
		t.Error("an operation was queued twice")
	}
	check(j.RefuseNote(t.Context(), "y", "no"))
	check(j.DropNotes(t.Context(), "z"))
	now := time.UnixMilli(1234).UTC()
	check(j.KeepCopy(t.Context(), a, []byte("old"), now.Add(-time.Hour)))
	check(j.KeepCopy(t.Context(), a, []byte("new"), now))
	check(j.Close())

	j = open()
	defer j.Close()
	waiting, err := j.Notes(t.Context(), a, false)
	refused, err2 := j.Notes(t.Context(), a, true)
	if err = errors.Join(err, err2); err != nil || len(waiting) != 1 || waiting[0].Operation != "x" ||
		len(refused) != 1 || refused[0].Operation != "y" || refused[0].Refused != "no" {
		t.Fatalf("%+v, %+v, %v", waiting, refused, err)
	}
	if data, at, err := j.Copy(t.Context(), a); err != nil || string(data) != "new" || !at.Equal(now) {
		t.Fatalf("%s, %v, %v", data, at, err)
	}
	if _, _, err := j.Copy(t.Context(), b); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another run's copy: %v", err)
	}
	if refs, err := j.BoardRuns(t.Context()); err != nil || len(refs) != 2 {
		t.Fatalf("%v, %v", refs, err)
	}

	// Refused rather than lost, and what is there can still be settled.
	if err := j.QueueNote(t.Context(), a, Note{Operation: "big", Data: make([]byte, MaxNoteBytes)}); !errors.Is(err, ErrFull) {
		t.Errorf("over the limit: %v", err)
	}
	free = 0
	if err := j.QueueNote(t.Context(), a, Note{Operation: "v", Data: []byte("d")}); !errors.Is(err, ErrLowDisk) {
		t.Errorf("without space: %v", err)
	}
	check(j.DropNotes(t.Context(), "x", "y"))
	check(j.DropCopy(t.Context(), a))
	if refs, err := j.BoardRuns(t.Context()); err != nil || len(refs) != 1 || refs[0] != b {
		t.Fatalf("%v, %v", refs, err)
	}
}
