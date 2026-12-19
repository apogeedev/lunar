package board

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/apogeedev/bdd"
)

// Column is a stage key. The board always has all four, in the order of Columns.
type Column string

const (
	Draft      Column = "draft"
	InProgress Column = "in_progress"
	InReview   Column = "in_review"
	Done       Column = "done"
)

// Columns lists the stages in display order.
var Columns = []Column{Draft, InProgress, InReview, Done}

var columnNames = map[Column]string{Draft: "Draft", InProgress: "In progress", InReview: "In review", Done: "Done"}

// columnStatus is the status written when a card is moved into a column.
var columnStatus = map[Column]bdd.Status{
	Draft:      bdd.StatusOpen,
	InProgress: bdd.StatusInProgress,
	InReview:   bdd.StatusAwaitingReview,
	Done:       bdd.StatusClosed,
}

// Unassigned is the display name of the lane for cards without a project.
const Unassigned = "Unassigned"

const (
	projectPrefix = "project:"
	columnPrefix  = "col:"
	archivedLabel = "archived"
	// reopeningLabel marks a card that is part way out of Done; see Move.
	reopeningLabel = "lunar:reopening"
)

// Board is the read contract: every field comes from one logical board state.
type Board struct {
	// Columns holds the four stages with their totals across all lanes.
	Columns []Stage `json:"columns"`
	// Lanes holds the Unassigned lane, followed by the visible catalog
	// projects in order. Empty lanes are included.
	Lanes     []Lane `json:"lanes"`
	CardCount int    `json:"cardCount"`
}

// Stage is a column heading.
type Stage struct {
	Key   Column `json:"key"`
	Name  string `json:"name"`
	Count int    `json:"count"`
}

// Lane is one project row. Slug is empty for the Unassigned lane.
type Lane struct {
	Slug  string `json:"slug"`
	Name  string `json:"name"`
	Hint  string `json:"hint"`
	Color string `json:"color"`
	// Cells has one entry per column, in display order.
	Cells []Cell `json:"cells"`
}

// Cell is the cards of one lane in one column: in Done the most recently updated
// first, elsewhere the oldest first.
type Cell struct {
	Column Column `json:"column"`
	Count  int    `json:"count"`
	Cards  []Card `json:"cards"`
}

// Card is a board card. Project is a catalog slug, empty when unassigned.
// Description is the original text, to be rendered with line breaks intact.
type Card struct {
	ID          string `json:"id"`
	Project     string `json:"project"`
	Column      Column `json:"column"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Archived    bool   `json:"archived"`
}

// CardDetail is a card with the display names of its lane and column, its dates
// and its notes, oldest first.
type CardDetail struct {
	Card
	ProjectName string    `json:"projectName"`
	ColumnName  string    `json:"columnName"`
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
	Notes       []Note    `json:"notes"`
}

// Note is a comment on a card.
type Note struct {
	Body      string    `json:"body"`
	Author    string    `json:"author"`
	CreatedAt time.Time `json:"createdAt"`
}

// Card returns the unarchived card with id, and ErrCardNotFound otherwise. Cards
// of hidden projects are found too: their agents may still be live.
func (s *Store) Card(ctx context.Context, id string) (CardDetail, error) {
	projects, cards, err := s.load(ctx)
	if err != nil {
		return CardDetail{}, err
	}
	i := slices.IndexFunc(cards, func(card Card) bool { return card.ID == id })
	if i < 0 {
		return CardDetail{}, fmt.Errorf("card %q: %w", id, ErrCardNotFound)
	}
	detail := detailOf(projects, cards[i])
	if err := s.addRecord(ctx, &detail); err != nil {
		if errors.Is(err, bdd.ErrNotFound) {
			err = ErrCardNotFound
		}
		return CardDetail{}, fmt.Errorf("card %q: %w", id, err)
	}
	return detail, nil
}

// CardForDisplay returns the card with id for reading its details, archived or
// not. Unlike Card, which launch and resume use to refuse archived cards, an
// archived record is included along with its notes and project name. A missing
// card is ErrCardNotFound.
func (s *Store) CardForDisplay(ctx context.Context, id string) (CardDetail, error) {
	var projects []Project
	var record *bdd.Card
	err := s.locked(ctx, func(c catalog) (err error) {
		if projects, err = c.projects(ctx); err != nil {
			return err
		}
		record, err = s.cards.GetCard(ctx, id)
		if errors.Is(err, bdd.ErrNotFound) {
			return fmt.Errorf("card %q: %w", id, ErrCardNotFound)
		}
		return err
	})
	if err != nil {
		return CardDetail{}, err
	}
	hidden := map[string]bool{}
	for _, p := range projects {
		hidden[p.Slug] = p.Hidden
	}
	detail := detailOf(projects, Card{
		ID:          record.ID,
		Project:     projectOf(*record, hidden),
		Column:      columnOf(*record),
		Title:       record.Title,
		Description: record.Description,
		Archived:    slices.Contains(record.Labels, archivedLabel),
	})
	if err := s.fillRecord(ctx, &detail, record); err != nil {
		if errors.Is(err, bdd.ErrNotFound) {
			err = ErrCardNotFound
		}
		return CardDetail{}, fmt.Errorf("card %q: %w", id, err)
	}
	return detail, nil
}

// detailOf projects a board card to its detail display names.
func detailOf(projects []Project, card Card) CardDetail {
	detail := CardDetail{Card: card, ProjectName: Unassigned, ColumnName: columnNames[card.Column]}
	for _, p := range projects {
		if p.Slug == detail.Project {
			detail.ProjectName = p.Label
		}
	}
	return detail
}

// addRecord fills in what the board does not load for every card.
func (s *Store) addRecord(ctx context.Context, detail *CardDetail) error {
	record, err := s.cards.GetCard(ctx, detail.ID)
	if err != nil {
		return err
	}
	return s.fillRecord(ctx, detail, record)
}

func (s *Store) fillRecord(ctx context.Context, detail *CardDetail, record *bdd.Card) error {
	notes, err := s.cards.Notes(ctx, detail.ID)
	if err != nil {
		return err
	}
	detail.CreatedAt, detail.UpdatedAt = record.CreatedAt, record.UpdatedAt
	detail.Notes = make([]Note, len(notes))
	for i, note := range notes {
		detail.Notes[i] = Note{Body: note.Body, Author: note.Author, CreatedAt: note.CreatedAt}
	}
	return nil
}

// SearchResult is one card match for the global card search.
type SearchResult struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Column   Column `json:"column"`
	Archived bool   `json:"archived"`
}

const searchLimit = 20

// Search finds the cards of this board matching query, across every project,
// column and archived state, through bdd's literal substring search. A trimmed
// blank query returns no results. An exact card ID comes first even when newer
// cards also match; the rest keep bdd's recency order. At most searchLimit
// results are returned.
func (s *Store) Search(ctx context.Context, query string) ([]SearchResult, error) {
	query = strings.TrimSpace(query)
	results := make([]SearchResult, 0)
	if query == "" {
		return results, nil
	}
	var exact *bdd.Card
	record, err := s.cards.GetCard(ctx, query)
	switch {
	case err == nil:
		exact = record
	case errors.Is(err, bdd.ErrNotFound):
	default:
		return nil, fmt.Errorf("search cards: %w", err)
	}
	stored, err := s.cards.SearchCards(ctx, bdd.SearchOptions{Query: query, All: true, Limit: searchLimit})
	if err != nil {
		return nil, fmt.Errorf("search cards: %w", err)
	}
	if exact != nil {
		results = append(results, searchResult(*exact))
	}
	for _, record := range stored {
		if exact != nil && record.ID == exact.ID {
			continue
		}
		if len(results) == searchLimit {
			break
		}
		results = append(results, searchResult(record))
	}
	return results, nil
}

func searchResult(record bdd.Card) SearchResult {
	return SearchResult{
		ID:       record.ID,
		Title:    record.Title,
		Column:   columnOf(record),
		Archived: slices.Contains(record.Labels, archivedLabel),
	}
}

// Read returns the current board. Archived cards and cards of hidden projects
// are left out of cells and counts.
func (s *Store) Read(ctx context.Context) (Board, error) {
	projects, cards, err := s.load(ctx)
	if err != nil {
		return Board{}, err
	}
	return assemble(projects, cards), nil
}

// load returns every project and unarchived card, hidden ones included, from
// one logical board state. The cards of each column are in the order of Cell.
func (s *Store) load(ctx context.Context) ([]Project, []Card, error) {
	var projects []Project
	var stored []bdd.Card
	err := s.locked(ctx, func(c catalog) (err error) {
		if projects, err = c.projects(ctx); err != nil {
			return err
		}
		stored, err = s.cards.ListCards(ctx, bdd.ListOptions{All: true})
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	var open, done []bdd.Card
	for _, record := range stored {
		if columnOf(record) == Done {
			done = append(done, record)
		} else {
			open = append(open, record)
		}
	}
	slices.SortFunc(open, func(a, b bdd.Card) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
	})
	// Not by ClosedAt, which Move does not set.
	slices.SortFunc(done, func(a, b bdd.Card) int {
		return cmp.Or(b.UpdatedAt.Compare(a.UpdatedAt), cmp.Compare(a.ID, b.ID))
	})
	hidden := map[string]bool{}
	for _, p := range projects {
		hidden[p.Slug] = p.Hidden
	}
	var cards []Card
	for _, record := range append(open, done...) {
		if slices.Contains(record.Labels, archivedLabel) {
			continue
		}
		cards = append(cards, Card{
			ID:          record.ID,
			Project:     projectOf(record, hidden),
			Column:      columnOf(record),
			Title:       record.Title,
			Description: record.Description,
		})
	}
	return projects, cards, nil
}

// projectOf returns the slug of the project a stored card is labelled with,
// preferring a visible one. A label naming no catalog project leaves the card
// unassigned, so that a mistyped label cannot lose it.
//
// hidden has an entry for every catalog slug.
func projectOf(card bdd.Card, hidden map[string]bool) string {
	found := ""
	for _, label := range card.Labels {
		slug, ok := strings.CutPrefix(label, projectPrefix)
		if !ok {
			continue
		}
		isHidden, known := hidden[slug]
		if known && !isHidden {
			return slug
		}
		if known && found == "" {
			found = slug
		}
	}
	return found
}

func assemble(projects []Project, cards []Card) Board {
	bySlug := map[string][]Card{}
	for _, card := range cards {
		bySlug[card.Project] = append(bySlug[card.Project], card)
	}

	b := Board{}
	for _, key := range Columns {
		b.Columns = append(b.Columns, Stage{Key: key, Name: columnNames[key]})
	}
	addLane := func(lane Lane) {
		for i, key := range Columns {
			cell := Cell{Column: key, Cards: []Card{}}
			for _, card := range bySlug[lane.Slug] {
				if card.Column == key {
					cell.Cards = append(cell.Cards, card)
				}
			}
			cell.Count = len(cell.Cards)
			b.Columns[i].Count += cell.Count
			b.CardCount += cell.Count
			lane.Cells = append(lane.Cells, cell)
		}
		b.Lanes = append(b.Lanes, lane)
	}
	addLane(Lane{Name: Unassigned})
	for _, p := range projects {
		if !p.Hidden {
			addLane(Lane{Slug: p.Slug, Name: p.Label, Hint: p.Hint, Color: p.Color})
		}
	}
	return b
}

// columnOf maps a stored card to its column.
func columnOf(card bdd.Card) Column {
	if slices.Contains(card.Labels, reopeningLabel) {
		return Done
	}
	switch card.Status {
	case bdd.StatusInProgress:
		return InProgress
	case bdd.StatusAwaitingReview:
		return InReview
	case bdd.StatusClosed:
		return Done
	case bdd.StatusBlocked, bdd.StatusDeferred:
		for _, label := range card.Labels {
			if key, ok := strings.CutPrefix(label, columnPrefix); ok && columnNames[Column(key)] != "" {
				return Column(key)
			}
		}
		return InProgress
	}
	return Draft
}
