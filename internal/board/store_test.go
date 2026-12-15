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
	"time"

	"github.com/apogeedev/bdd"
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
	want := `{"columns":[{"key":"draft","name":"Draft","count":0},{"key":"in_progress","name":"In progress","count":0},{"key":"in_review","name":"In review","count":0},{"key":"done","name":"Done","count":0}],"lanes":[{"slug":"","name":"Unassigned","hint":"","color":"","cells":[{"column":"draft","count":0,"cards":[]},{"column":"in_progress","count":0,"cards":[]},{"column":"in_review","count":0,"cards":[]},{"column":"done","count":0,"cards":[]}]}],"cardCount":0}`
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
	project(t, s, "secret", 0)
	text := "  Line one\n\n\tline two é 🌙\r\ntrailing  \n"
	a := card(t, s, "first", " Title ", text)
	loose := card(t, s, "", "Loose", "")
	card(t, s, "secret", "Unseen", "")
	must(t, s.RemoveProject(ctx, "secret"))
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
	if want := []string{Unassigned, "Label first", "Label later", "Label empty"}; !slices.Equal(names, want) {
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
	if b := read(t, s); b.CardCount != 0 || b.Lanes[0].Cells[0].Count != 0 || b.Columns[0].Count != 0 {
		t.Fatalf("archived card visible: %+v", b)
	}
	if err := s.Move(ctx, c.ID, "", Done); !errors.Is(err, ErrCardNotFound) {
		t.Fatalf("move archived = %v", err)
	}
}

func TestCellOrder(t *testing.T) {
	s := open(t, t.TempDir())
	project(t, s, "first", 1)
	order := func(column Column, want ...Card) {
		t.Helper()
		var got, ids []string
		for _, c := range read(t, s).Lanes[1].Cells[slices.Index(Columns, column)].Cards {
			got = append(got, c.ID)
		}
		for _, c := range want {
			ids = append(ids, c.ID)
		}
		if !slices.Equal(got, ids) {
			t.Fatalf("%s = %v, want %v", column, got, ids)
		}
	}
	a, b, c := card(t, s, "first", "A", ""), card(t, s, "first", "B", ""), card(t, s, "first", "C", "")
	order(Draft, a, b, c)
	// Updated in another order than created, which only Done follows.
	for _, moved := range []Card{b, c, a} {
		must(t, s.Move(ctx, moved.ID, "first", InProgress))
	}
	order(InProgress, a, b, c)
	for _, moved := range []Card{b, c, a} {
		must(t, s.Move(ctx, moved.ID, "first", Done))
	}
	order(Done, a, c, b)
	must(t, s.Retitle(ctx, b.ID, "B", "B again"))
	order(Done, b, a, c)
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
	must(t, s.RemoveProject(ctx, "a"))
	if got := laneSlugs(read(t, s)); !slices.Equal(got, []string{""}) {
		t.Fatalf("lanes = %q", got)
	}
	if err := s.RemoveProject(ctx, "a"); !errors.Is(err, ErrProjectNotFound) {
		t.Fatalf("remove again = %v", err)
	}
	if err := s.RemoveProject(ctx, ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("remove Unassigned = %v", err)
	}
	if err := s.AddProject(ctx, Project{Slug: "a", Label: "again", Color: "red"}); !errors.Is(err, ErrProjectExists) {
		t.Fatalf("add hidden slug = %v", err)
	}
}

func laneSlugs(b Board) []string {
	var slugs []string
	for _, lane := range b.Lanes {
		slugs = append(slugs, lane.Slug)
	}
	return slugs
}

func TestCardDatesAndNotes(t *testing.T) {
	s := open(t, t.TempDir())
	c := card(t, s, "", "card", "text")
	plain, err := s.Card(ctx, c.ID)
	must(t, err)
	if plain.Notes == nil || len(plain.Notes) != 0 || plain.CreatedAt.IsZero() || plain.UpdatedAt.IsZero() {
		t.Fatalf("without notes = %+v", plain)
	}

	for _, body := range []string{"first", "second\n**line**"} {
		_, err := s.cards.AddNote(ctx, bdd.AddNote{CardID: c.ID, Body: body, Author: "qa"})
		must(t, err)
	}
	record, err := s.cards.GetCard(ctx, c.ID)
	must(t, err)
	noted, err := s.Card(ctx, c.ID)
	must(t, err)
	if len(noted.Notes) != 2 || noted.Notes[0].Body != "first" || noted.Notes[1].Body != "second\n**line**" ||
		noted.Notes[1].Author != "qa" || noted.Notes[1].CreatedAt.IsZero() {
		t.Fatalf("notes = %+v", noted.Notes)
	}
	if !noted.CreatedAt.Equal(record.CreatedAt) || !noted.UpdatedAt.Equal(record.UpdatedAt) {
		t.Fatalf("dates = %v, %v; want %v, %v", noted.CreatedAt, noted.UpdatedAt, record.CreatedAt, record.UpdatedAt)
	}
}

// Removing a project takes its cards off the board without writing them, and
// adding its name again, here after a restart, brings back the same board.
func TestRemoveAndRestoreProject(t *testing.T) {
	root := t.TempDir()
	s := open(t, root)
	for _, name := range []string{"Field Notes", "Other"} {
		_, err := s.CreateProject(ctx, name)
		must(t, err)
	}
	draft := card(t, s, "field-notes", "draft", "text")
	done := card(t, s, "field-notes", "done", "")
	must(t, s.Move(ctx, done.ID, "field-notes", Done))
	gone := card(t, s, "field-notes", "archived", "")
	must(t, s.Move(ctx, gone.ID, "field-notes", Done))
	must(t, s.Archive(ctx, gone.ID))
	records := func() []bdd.Card {
		t.Helper()
		cards, err := s.cards.ListCards(ctx, bdd.ListOptions{All: true})
		must(t, err)
		return cards
	}
	stored, before := records(), read(t, s)

	must(t, s.RemoveProject(ctx, "field-notes"))
	b := read(t, s)
	if got := laneSlugs(b); !slices.Equal(got, []string{"", "other"}) || b.CardCount != 0 || b.Columns[0].Count != 0 || b.Columns[3].Count != 0 {
		t.Fatalf("board = %+v", b)
	}

	// A live agent's card is still found; an archived one is not.
	detail, err := s.Card(ctx, draft.ID)
	if err != nil || detail.Card != draft || detail.ProjectName != "Field Notes" || detail.ColumnName != "Draft" {
		t.Fatalf("hidden card = %+v, %v", detail, err)
	}
	if _, err := s.Card(ctx, gone.ID); !errors.Is(err, ErrCardNotFound) {
		t.Fatalf("archived card = %v", err)
	}

	// A stale tab cannot put a card where it would vanish.
	if _, err := s.CreateCard(ctx, "field-notes", "lost", ""); !errors.Is(err, ErrProjectNotFound) {
		t.Fatalf("create = %v", err)
	}
	if err := s.Move(ctx, done.ID, "field-notes", Draft); !errors.Is(err, ErrProjectNotFound) {
		t.Fatalf("move = %v", err)
	}
	if after := records(); !reflect.DeepEqual(stored, after) {
		t.Fatalf("cards changed:\n%+v\n%+v", stored, after)
	}

	must(t, s.Close())
	s = open(t, root)
	p, err := s.CreateProject(ctx, " fIELD notes ")
	if err != nil || p.Slug != "field-notes" || p.Label != "Field Notes" || p.Hidden {
		t.Fatalf("restored = %+v, %v", p, err)
	}
	if after := read(t, s); !reflect.DeepEqual(before, after) {
		t.Fatalf("board changed:\n%+v\n%+v", before, after)
	}
	if after := records(); !reflect.DeepEqual(stored, after) {
		t.Fatalf("cards changed:\n%+v\n%+v", stored, after)
	}

	must(t, s.RemoveProject(ctx, "field-notes"))
	must(t, s.Move(ctx, draft.ID, "other", InReview))
	if got := find(t, read(t, s), draft.ID); got.Project != "other" || got.Column != InReview {
		t.Fatalf("moved out = %+v", got)
	}
}

func TestProjectLabels(t *testing.T) {
	s := open(t, t.TempDir())
	project(t, s, "hidden", 0)
	project(t, s, "shown", 0)
	must(t, s.RemoveProject(ctx, "hidden"))
	label := func(labels ...string) string {
		t.Helper()
		c := card(t, s, "", "t", "")
		for _, l := range labels {
			_, err := s.cards.AddLabel(ctx, c.ID, l, actor)
			must(t, err)
		}
		return c.ID
	}
	foo := label("project:foo")
	both := label("project:hidden", "project:shown")
	off := label("project:foo", "project:hidden")

	b := read(t, s)
	if got := find(t, b, foo); got.Project != "" {
		t.Fatalf("unknown label: %+v", got)
	}
	if got := find(t, b, both); got.Project != "shown" {
		t.Fatalf("hidden and visible labels: %+v", got)
	}
	if got, err := s.Card(ctx, off); err != nil || got.Project != "hidden" || b.CardCount != 2 {
		t.Fatalf("unknown and hidden labels: %+v, %v, %d cards", got, err, b.CardCount)
	}

	_, err := s.CreateProject(ctx, "foo")
	must(t, err)
	b = read(t, s)
	for _, id := range []string{foo, off} {
		if got := find(t, b, id); got.Project != "foo" {
			t.Fatalf("after adding foo: %+v", got)
		}
	}
}

// Older boards can have two lanes of one name. Both can be removed and restored.
func TestRestoreSameNames(t *testing.T) {
	s := open(t, t.TempDir())
	for i, slug := range []string{"twin", "twin-2"} {
		must(t, s.AddProject(ctx, Project{Slug: slug, Label: "Twin", Color: "red", Ordering: i}))
	}
	must(t, s.RemoveProject(ctx, "twin-2"))
	if p, err := s.CreateProject(ctx, "twin"); err != nil || p.Slug != "twin-2" {
		t.Fatalf("with one visible = %+v, %v", p, err)
	}
	must(t, s.RemoveProject(ctx, "twin"))
	must(t, s.RemoveProject(ctx, "twin-2"))
	for _, want := range []string{"twin", "twin-2"} {
		if p, err := s.CreateProject(ctx, "twin"); err != nil || p.Slug != want {
			t.Fatalf("restored %+v, %v, want %s", p, err, want)
		}
	}
	if _, err := s.CreateProject(ctx, "twin"); !errors.Is(err, ErrProjectExists) {
		t.Fatalf("third = %v", err)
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
		wg.Add(2)
		go func() { defer wg.Done(); _, createErr = first.CreateCard(ctx, slug, "t", "") }()
		go func() { defer wg.Done(); removeErr = second.RemoveProject(ctx, slug) }()
		wg.Wait()
		// Whichever came first, the card is not on the board.
		if removeErr != nil || createErr != nil && !errors.Is(createErr, ErrProjectNotFound) {
			t.Fatalf("create = %v, remove = %v", createErr, removeErr)
		}
		if b := read(t, first); b.CardCount != 0 || len(b.Lanes) != 1 {
			t.Fatalf("board = %+v", b)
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
	create("C", "c")
	create("C++", "c-2")
	create("月", "project")
	create(strings.Repeat("é", MaxProjectName), "project-2")
	create(strings.Repeat("a", 47)+" bc", strings.Repeat("a", 47))

	var names []string
	for _, lane := range read(t, s).Lanes[:4] {
		names = append(names, lane.Name)
	}
	if want := []string{Unassigned, "Label seeded", "Zeta Lane!", "Zeta lane"}; !slices.Equal(names, want) {
		t.Fatalf("lanes = %v", names)
	}
	for _, name := range []string{"", " \t", strings.Repeat("a", MaxProjectName+1), "\xff"} {
		if _, err := s.CreateProject(ctx, name); !errors.Is(err, ErrInvalid) {
			t.Fatalf("CreateProject(%q) = %v", name, err)
		}
	}

	if _, err := s.CreateProject(ctx, " zeta LANE! "); !errors.Is(err, ErrProjectExists) {
		t.Fatalf("visible name = %v", err)
	}
	// A hidden project keeps its slug from a different name.
	must(t, s.RemoveProject(ctx, "c"))
	create("C#", "c-3")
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
	if b := read(t, s); b.CardCount != 0 || b.Columns[3].Count != 0 || b.Lanes[1].Cells[3].Count != 0 {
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

func TestMoveProject(t *testing.T) {
	root := t.TempDir()
	s := open(t, root)
	// Equal ordering values: the catalog falls back to created_at, then slug.
	for _, slug := range []string{"a", "b", "c", "d"} {
		project(t, s, slug, 0)
	}
	order := func(want ...string) {
		t.Helper()
		if got := laneSlugs(read(t, s))[1:]; !slices.Equal(got, want) {
			t.Fatalf("lanes = %q, want %q", got, want)
		}
	}
	order("a", "b", "c", "d")
	must(t, s.MoveProject(ctx, "c", "a"))
	order("c", "a", "b", "d")
	must(t, s.MoveProject(ctx, "c", ""))
	order("a", "b", "d", "c")
	must(t, s.MoveProject(ctx, "a", "c"))
	order("b", "d", "a", "c")
	must(t, s.MoveProject(ctx, "d", "d"))
	order("b", "d", "a", "c")
	must(t, s.MoveProject(ctx, "d", "a"))
	order("b", "d", "a", "c")

	// A hidden project keeps its place among the others.
	must(t, s.RemoveProject(ctx, "d"))
	must(t, s.MoveProject(ctx, "c", "b"))
	order("c", "b", "a")
	if _, err := s.CreateProject(ctx, "Label d"); err != nil {
		t.Fatal(err)
	}
	order("c", "b", "d", "a")

	// A project created after a move goes last.
	if _, err := s.CreateProject(ctx, "E"); err != nil {
		t.Fatal(err)
	}
	order("c", "b", "d", "a", "e")

	must(t, s.RemoveProject(ctx, "d"))
	for _, tc := range []struct{ slug, before string }{{"nowhere", ""}, {"a", "nowhere"}, {"d", ""}, {"a", "d"}} {
		if err := s.MoveProject(ctx, tc.slug, tc.before); !errors.Is(err, ErrProjectNotFound) {
			t.Fatalf("MoveProject(%q, %q) = %v", tc.slug, tc.before, err)
		}
	}
	if err := s.MoveProject(ctx, "", "a"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("move Unassigned = %v", err)
	}
	order("c", "b", "a", "e")

	// Cards follow their project, and the order survives reopening.
	c := card(t, s, "a", "follows", "")
	must(t, s.MoveProject(ctx, "a", "c"))
	if got := find(t, read(t, s), c.ID); got.Project != "a" {
		t.Fatalf("card project = %q", got.Project)
	}
	if got := laneSlugs(read(t, open(t, root))); !slices.Equal(got, []string{"", "a", "c", "b", "e"}) {
		t.Fatalf("reopened lanes = %q", got)
	}
}

func TestRetitle(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	card, err := s.CreateCard(ctx, "", "First", "words")
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct{ from, to, want string }{
		{"First", "Second", "Second"},
		{"First", "Third", "Second"}, // changed since
	} {
		if err := s.Retitle(ctx, card.ID, step.from, step.to); err != nil {
			t.Fatal(err)
		}
		if got, err := s.Card(ctx, card.ID); err != nil || got.Title != step.want || got.Description != "words" {
			t.Errorf("%q to %q: %+v, %v", step.from, step.to, got, err)
		}
	}
	if err := s.Retitle(ctx, card.ID, "Second", " "); !errors.Is(err, ErrInvalid) {
		t.Errorf("blank title: %v", err)
	}
	if err := s.Retitle(ctx, "lunar-none", "a", "b"); !errors.Is(err, ErrCardNotFound) {
		t.Errorf("no such card: %v", err)
	}
}

// A title change is recorded as bdd records its own: a new revision, and an
// update event carrying the title.
func TestRetitleRecordsAnUpdate(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	card, err := s.CreateCard(ctx, "", "First", "words")
	if err != nil {
		t.Fatal(err)
	}
	before, err := s.cards.GetCard(ctx, card.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Retitle(ctx, card.ID, "First", "Second"); err != nil {
		t.Fatal(err)
	}
	after, err := s.cards.GetCard(ctx, card.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Title != "Second" || after.Revision != before.Revision+1 || !after.UpdatedAt.After(before.UpdatedAt) {
		t.Errorf("before %+v, after %+v", before, after)
	}
	events, err := s.cards.Events(ctx, card.ID)
	if err != nil {
		t.Fatal(err)
	}
	last := events[len(events)-1]
	if last.Action != "update" || last.Revision != after.Revision || last.Actor != actor ||
		string(last.Payload) != `{"title":"Second"}` {
		t.Errorf("last event %+v (payload %s)", last, last.Payload)
	}
	// What bdd's own update records, for comparison.
	title := "Third"
	if _, err := s.cards.UpdateCard(ctx, card.ID, bdd.UpdateCard{Title: &title, Actor: actor}); err != nil {
		t.Fatal(err)
	}
	if events, err = s.cards.Events(ctx, card.ID); err != nil {
		t.Fatal(err)
	}
	theirs := events[len(events)-1]
	if theirs.Action != last.Action || string(theirs.Payload) != `{"title":"Third"}` || theirs.Revision != last.Revision+1 {
		t.Errorf("bdd records %+v (payload %s), Retitle %+v", theirs, theirs.Payload, last)
	}
}

// An edit committed by another bdd client while Retitle waits for the write
// lock is kept.
func TestRetitleKeepsAConcurrentEdit(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	card, err := s.CreateCard(ctx, "", "First", "words")
	if err != nil {
		t.Fatal(err)
	}
	other, err := sql.Open("sqlite", "file:"+s.cards.Path()+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	conn, err := other.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, "UPDATE cards SET title = 'Edited', revision = revision + 1 WHERE id = ?", card.ID); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.Retitle(ctx, card.ID, "First", "Generated") }()
	select {
	case err := <-done:
		t.Fatalf("Retitle did not wait for the other writer: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got, err := s.Card(ctx, card.ID); err != nil || got.Title != "Edited" {
		t.Errorf("after a concurrent edit: %+v, %v", got, err)
	}
}

// A database that another bdd has migrated since it was opened is not written to.
func TestRetitleRefusesAnotherSchema(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	card, err := s.CreateCard(ctx, "", "First", "words")
	if err != nil {
		t.Fatal(err)
	}
	before, err := s.cards.GetCard(ctx, card.ID)
	if err != nil {
		t.Fatal(err)
	}
	events, err := s.cards.Events(ctx, card.ID)
	if err != nil {
		t.Fatal(err)
	}
	other, err := sql.Open("sqlite", "file:"+s.cards.Path()+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err := other.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", cardsSchema+1)); err != nil {
		t.Fatal(err)
	}
	if err := s.Retitle(ctx, card.ID, "First", "Generated"); err == nil || !strings.Contains(err.Error(), "schema") {
		t.Errorf("on another schema: %v", err)
	}
	after, err := s.cards.GetCard(ctx, card.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Title != "First" || after.Revision != before.Revision || !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Errorf("before %+v, after %+v", before, after)
	}
	if got, err := s.cards.Events(ctx, card.ID); err != nil || len(got) != len(events) {
		t.Errorf("%d events, %d before, %v", len(got), len(events), err)
	}
}
