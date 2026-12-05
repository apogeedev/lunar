package board

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/viq111/bdd"
)

var ctx = context.Background()

func open(t *testing.T, root string) *Store {
	t.Helper()
	s, err := Open(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func read(t *testing.T, s *Store) Board {
	t.Helper()
	b, err := s.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func project(t *testing.T, s *Store, slug string, ordering int) {
	t.Helper()
	must(t, s.AddProject(ctx, Project{Slug: slug, Label: "Label " + slug, Color: "#52745C", Ordering: ordering}))
}

func card(t *testing.T, s *Store, project, title, description string) Card {
	t.Helper()
	c, err := s.CreateCard(ctx, project, title, description)
	must(t, err)
	return c
}

// find returns the single visible card with id.
func find(t *testing.T, b Board, id string) Card {
	t.Helper()
	var found []Card
	for _, lane := range b.Lanes {
		for _, cell := range lane.Cells {
			for _, c := range cell.Cards {
				if c.ID == id {
					found = append(found, c)
				}
			}
		}
	}
	if len(found) != 1 {
		t.Fatalf("card %s appears %d times", id, len(found))
	}
	return found[0]
}

func TestEmptyStore(t *testing.T) {
	data, err := json.Marshal(read(t, open(t, t.TempDir())))
	must(t, err)
	want := `{"columns":[{"key":"draft","name":"Draft","count":0},{"key":"in_progress","name":"In progress","count":0},{"key":"in_review","name":"In review","count":0},{"key":"done","name":"Done","count":0}],"lanes":[],"cardCount":0}`
	if string(data) != want {
		t.Fatalf("board = %s", data)
	}
}

func TestOpenRefusesDataRoot(t *testing.T) {
	parent := t.TempDir()
	for _, root := range []string{"relative", filepath.Join(parent, "Lunar ? board")} {
		if s, err := Open(ctx, root); !errors.Is(err, ErrInvalid) {
			t.Fatalf("Open(%q) = %v, %v", root, s, err)
		}
	}
	if entries, err := os.ReadDir(parent); err != nil || len(entries) != 0 {
		t.Fatalf("refused root left %v, %v", entries, err)
	}
}

func TestFixtureSurvivesReopen(t *testing.T) {
	// The odd characters check that the root is not read as DSN syntax.
	root := filepath.Join(t.TempDir(), "data #1 %20")
	s := open(t, root)
	project(t, s, "later", 2)
	project(t, s, "first", 1)
	project(t, s, "empty", 3)
	must(t, s.AddProject(ctx, Project{Slug: "secret", Label: "Hidden", Color: "red", Hidden: true}))
	text := "  Line one\n\n\tline two é 🌙\r\ntrailing  \n"
	a := card(t, s, "first", " Title ", text)
	loose := card(t, s, "", "Loose", "")
	card(t, s, "secret", "Unseen", "")
	before := read(t, s)
	must(t, s.Close())

	s = open(t, root)
	after := read(t, s)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("board changed on reopen:\n%+v\n%+v", before, after)
	}
	var names []string
	for _, lane := range after.Lanes {
		names = append(names, lane.Name)
		if len(lane.Cells) != len(Columns) {
			t.Fatalf("lane %q has %d cells", lane.Name, len(lane.Cells))
		}
	}
	if want := []string{"Label first", "Label later", "Label empty", Unassigned}; !slices.Equal(names, want) {
		t.Fatalf("lanes = %v", names)
	}
	if got := find(t, after, a.ID); got != a || got.Title != " Title " || got.Description != text {
		t.Fatalf("card = %+v", got)
	}
	if got := find(t, after, loose.ID); got.Project != "" || got.Column != Draft {
		t.Fatalf("card = %+v", got)
	}
	if after.CardCount != 2 || after.Columns[0].Count != 2 {
		t.Fatalf("counts = %d, %+v", after.CardCount, after.Columns)
	}
}

func TestStatusMappingAndArchive(t *testing.T) {
	s := open(t, t.TempDir())
	for _, tc := range []struct {
		status bdd.Status
		labels []string
		want   Column
	}{
		{bdd.StatusOpen, nil, Draft},
		{bdd.StatusInProgress, nil, InProgress},
		{bdd.StatusAwaitingReview, nil, InReview},
		{bdd.StatusClosed, nil, Done},
		{bdd.StatusBlocked, nil, InProgress},
		{bdd.StatusBlocked, []string{"col:in_review"}, InReview},
		{bdd.StatusDeferred, []string{"col:bogus"}, InProgress},
		{bdd.StatusDeferred, []string{"col:draft"}, Draft},
		{bdd.StatusOpen, []string{"col:done", "project:nowhere"}, Draft},
		{"unheard_of", nil, Draft},
	} {
		got := columnOf(bdd.Card{Status: tc.status, Labels: tc.labels})
		if got != tc.want {
			t.Errorf("%s %v = %s, want %s", tc.status, tc.labels, got, tc.want)
		}
	}

	c := card(t, s, "", "Gone", "kept")
	_, err := s.cards.AddLabel(ctx, c.ID, archivedLabel, actor)
	must(t, err)
	if b := read(t, s); b.CardCount != 0 || len(b.Lanes) != 0 || b.Columns[0].Count != 0 {
		t.Fatalf("archived card visible: %+v", b)
	}
	if err := s.Move(ctx, c.ID, "", Done); !errors.Is(err, ErrCardNotFound) {
		t.Fatalf("move archived = %v", err)
	}
}

func TestMove(t *testing.T) {
	root := t.TempDir()
	s := open(t, root)
	project(t, s, "a", 0)
	project(t, s, "b", 0)
	c := card(t, s, "a", "T", "D")
	for _, step := range []struct {
		project string
		column  Column
	}{
		{"a", InProgress}, {"a", InReview}, {"a", Done}, {"b", Done}, {"a", Draft},
		{"b", Done}, {"", InReview}, {"b", InReview}, {"b", InReview},
	} {
		must(t, s.Move(ctx, c.ID, step.project, step.column))
		got := find(t, read(t, s), c.ID)
		if got.Project != step.project || got.Column != step.column {
			t.Fatalf("after move to %+v: %+v", step, got)
		}
	}
	for _, err := range []error{
		s.Move(ctx, c.ID, "nowhere", Done),
		s.Move(ctx, c.ID, "a", "bogus"),
		s.Move(ctx, "lunar-absent", "a", Done),
	} {
		if err == nil {
			t.Fatal("bad move accepted")
		}
	}
	if got := find(t, read(t, s), c.ID); got.Project != "b" || got.Column != InReview {
		t.Fatalf("rejected move changed card: %+v", got)
	}
}

// A failed write leaves the previous board. It also leaves the stored card,
// except on the path out of Done, where Move documents what remains.
func TestFailedWriteKeepsBoard(t *testing.T) {
	root := t.TempDir()
	s := open(t, root)
	project(t, s, "a", 0)
	project(t, s, "b", 0)
	open1 := card(t, s, "a", "open", "")
	done := card(t, s, "a", "done", "")
	must(t, s.Move(ctx, done.ID, "a", Done))
	before := read(t, s)
	stored := func(id string) bdd.Card {
		t.Helper()
		c, err := s.cards.GetCard(ctx, id)
		must(t, err)
		return *c
	}
	openBefore, doneBefore := stored(open1.ID), stored(done.ID)

	raw, err := sql.Open("sqlite", filepath.Join(root, ".bdd", "bdd.sqlite"))
	must(t, err)
	defer raw.Close()
	_, err = raw.Exec(`CREATE TRIGGER fail BEFORE INSERT ON labels WHEN new.label = 'project:b'
		BEGIN SELECT RAISE(ABORT, 'injected'); END`)
	must(t, err)

	for _, id := range []string{open1.ID, done.ID} {
		if err := s.Move(ctx, id, "b", InReview); err == nil {
			t.Fatal("move succeeded")
		}
	}
	if _, err := s.CreateCard(ctx, "b", "new", ""); err == nil {
		t.Fatal("create succeeded")
	}
	must(t, s.Close())
	s = open(t, root)
	if after := read(t, s); !reflect.DeepEqual(before, after) {
		t.Fatalf("board changed:\n%+v\n%+v", before, after)
	}
	if got := stored(open1.ID); !reflect.DeepEqual(got, openBefore) {
		t.Fatalf("open card changed:\n%+v\n%+v", openBefore, got)
	}
	got := stored(done.ID)
	if got.Status != bdd.StatusOpen || got.ClosedAt != nil || got.Revision <= doneBefore.Revision ||
		!slices.Contains(got.Labels, reopeningLabel) || !slices.Contains(got.Labels, "project:a") {
		t.Fatalf("half-reopened card = %+v", got)
	}

	// The half-reopened card can still be moved once writes work again.
	_, err = raw.Exec(`DROP TRIGGER fail`)
	must(t, err)
	for _, column := range []Column{Done, Draft} {
		must(t, s.Move(ctx, done.ID, "b", column))
		if got := find(t, read(t, s), done.ID); got.Column != column || got.Project != "b" {
			t.Fatalf("card = %+v", got)
		}
	}
}

// A target that cannot be stored as a label is refused before a move out of
// Done writes anything. Only a catalog row written outside AddProject can be one.
func TestMoveOutOfDoneValidatesFirst(t *testing.T) {
	s := open(t, t.TempDir())
	c := card(t, s, "", "done", "")
	must(t, s.Move(ctx, c.ID, "", Done))
	long := strings.Repeat("x", bdd.MaxLabelBytes)
	_, err := s.catalog.ExecContext(ctx, `INSERT INTO projects (slug, label, color) VALUES (?, 'Long', 'red')`, long)
	must(t, err)
	before, err := s.cards.GetCard(ctx, c.ID)
	must(t, err)

	if err := s.Move(ctx, c.ID, long, Draft); !errors.Is(err, ErrInvalid) {
		t.Fatalf("move = %v", err)
	}
	after, err := s.cards.GetCard(ctx, c.ID)
	must(t, err)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("card changed:\n%+v\n%+v", before, after)
	}
}

func TestProjects(t *testing.T) {
	s := open(t, t.TempDir())
	project(t, s, "a", 0)
	if err := s.AddProject(ctx, Project{Slug: "a", Label: "again", Color: "red"}); !errors.Is(err, ErrProjectExists) {
		t.Fatalf("duplicate = %v", err)
	}
	for _, p := range []Project{{Slug: "No Spaces", Label: "x", Color: "red"}, {Slug: "x", Label: " ", Color: "red"}, {Slug: "x", Label: "x"}} {
		if err := s.AddProject(ctx, p); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%+v = %v", p, err)
		}
	}
	if _, err := s.CreateCard(ctx, "nowhere", "t", ""); !errors.Is(err, ErrProjectNotFound) {
		t.Fatalf("create = %v", err)
	}
	c := card(t, s, "a", "t", "")
	if err := s.RemoveProject(ctx, "a"); !errors.Is(err, ErrProjectOccupied) {
		t.Fatalf("remove occupied = %v", err)
	}
	_, err := s.cards.AddLabel(ctx, c.ID, archivedLabel, actor)
	must(t, err)
	must(t, s.RemoveProject(ctx, "a"))
	if b := read(t, s); len(b.Lanes) != 0 {
		t.Fatalf("board = %+v", b)
	}
	if kept, err := s.cards.GetCard(ctx, c.ID); err != nil || !slices.Contains(kept.Labels, "project:a") {
		t.Fatalf("archived record = %+v, %v", kept, err)
	}
	if err := s.RemoveProject(ctx, "a"); !errors.Is(err, ErrProjectNotFound) {
		t.Fatalf("remove again = %v", err)
	}
}

// Two handles stand in for two processes sharing a data root.
func TestRemovalSerializedWithCreation(t *testing.T) {
	root := t.TempDir()
	first, second := open(t, root), open(t, root)
	for i := range 20 {
		slug := fmt.Sprintf("p%d", i)
		project(t, first, slug, 0)
		var wg sync.WaitGroup
		var createErr, removeErr error
		var made Card
		wg.Add(2)
		go func() { defer wg.Done(); made, createErr = first.CreateCard(ctx, slug, "t", "") }()
		go func() { defer wg.Done(); removeErr = second.RemoveProject(ctx, slug) }()
		wg.Wait()
		switch {
		case createErr == nil && errors.Is(removeErr, ErrProjectOccupied):
			must(t, first.Move(ctx, made.ID, "", Draft))
			must(t, first.RemoveProject(ctx, slug))
		case removeErr == nil && errors.Is(createErr, ErrProjectNotFound):
		default:
			t.Fatalf("create = %v, remove = %v", createErr, removeErr)
		}
	}
}

func TestCancelKeepsLock(t *testing.T) {
	s := open(t, t.TempDir())
	cancelled, cancel := context.WithCancel(ctx)
	must(t, s.locked(cancelled, func(c catalog) error {
		cancel()
		return nil
	}))
}

func TestConcurrentFirstOpen(t *testing.T) {
	root := t.TempDir()
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, err := Open(ctx, root)
			if err != nil {
				t.Error(err)
				return
			}
			s.Close()
		}()
	}
	wg.Wait()
}

func TestCreateProject(t *testing.T) {
	s := open(t, t.TempDir())
	project(t, s, "seeded", 5)
	create := func(name, slug string) {
		t.Helper()
		p, err := s.CreateProject(ctx, name)
		must(t, err)
		if p.Slug != slug || p.Label != strings.TrimSpace(name) {
			t.Fatalf("CreateProject(%q) = %+v", name, p)
		}
	}
	create(" Zeta Lane! ", "zeta-lane")
	create("Zeta lane", "zeta-lane-2")
	create("月", "project")
	create(strings.Repeat("é", MaxProjectName), "project-2")
	create(strings.Repeat("a", 47)+" bc", strings.Repeat("a", 47))

	var names []string
	for _, lane := range read(t, s).Lanes[:3] {
		names = append(names, lane.Name)
	}
	if want := []string{"Label seeded", "Zeta Lane!", "Zeta lane"}; !slices.Equal(names, want) {
		t.Fatalf("lanes = %v", names)
	}
	for _, name := range []string{"", " \t", strings.Repeat("a", MaxProjectName+1), "\xff"} {
		if _, err := s.CreateProject(ctx, name); !errors.Is(err, ErrInvalid) {
			t.Fatalf("CreateProject(%q) = %v", name, err)
		}
	}

	// A slug still carried by an archived record is not reused.
	c := card(t, s, "zeta-lane", "old", "")
	_, err := s.cards.AddLabel(ctx, c.ID, archivedLabel, actor)
	must(t, err)
	must(t, s.RemoveProject(ctx, "zeta-lane"))
	create("Zeta lane", "zeta-lane-3")
}

// A removed project's slug stays taken, even with no record carrying it, so a
// delete confirmed against a stale board cannot remove a replacement.
func TestRemovedSlugNotReused(t *testing.T) {
	root := t.TempDir()
	s := open(t, root)
	old, err := s.CreateProject(ctx, "Field-Notes")
	must(t, err)
	must(t, s.RemoveProject(ctx, old.Slug))
	must(t, s.Close())

	s = open(t, root)
	replacement, err := s.CreateProject(ctx, "Field Notes")
	must(t, err)
	if replacement.Slug == old.Slug {
		t.Fatalf("slug %q reused", old.Slug)
	}
	if err := s.RemoveProject(ctx, old.Slug); !errors.Is(err, ErrProjectNotFound) {
		t.Fatalf("stale remove = %v", err)
	}
	if err := s.AddProject(ctx, Project{Slug: old.Slug, Label: "x", Color: "red"}); !errors.Is(err, ErrProjectExists) {
		t.Fatalf("add removed slug = %v", err)
	}
	if lanes := read(t, s).Lanes; len(lanes) != 1 || lanes[0].Slug != replacement.Slug {
		t.Fatalf("lanes = %+v", lanes)
	}
}

func TestArchive(t *testing.T) {
	root := t.TempDir()
	s := open(t, root)
	project(t, s, "atlas", 0)
	c := card(t, s, "atlas", "title", "line one\nline two")

	if err := s.Archive(ctx, c.ID); !errors.Is(err, ErrCardNotDone) {
		t.Fatalf("archive draft = %v", err)
	}
	if err := s.Archive(ctx, "lunar-missing"); !errors.Is(err, ErrCardNotFound) {
		t.Fatalf("archive missing = %v", err)
	}
	must(t, s.Move(ctx, c.ID, "atlas", Done))
	before, err := s.cards.GetCard(ctx, c.ID)
	must(t, err)

	must(t, s.Archive(ctx, c.ID))
	archived, err := s.cards.GetCard(ctx, c.ID)
	must(t, err)
	must(t, s.Archive(ctx, c.ID))
	must(t, s.Close())

	s = open(t, root)
	if b := read(t, s); b.CardCount != 0 || b.Columns[3].Count != 0 || b.Lanes[0].Cells[3].Count != 0 {
		t.Fatalf("archived card still shown: %+v", b)
	}
	kept, err := s.cards.GetCard(ctx, c.ID)
	must(t, err)
	if kept.Revision != archived.Revision {
		t.Errorf("repeat changed the record: revision %d, then %d", archived.Revision, kept.Revision)
	}
	if kept.Title != before.Title || kept.Description != before.Description || kept.Status != before.Status ||
		!slices.Contains(kept.Labels, projectPrefix+"atlas") || !slices.Contains(kept.Labels, archivedLabel) {
		t.Errorf("record = %+v", kept)
	}
}
