package board

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/viq111/bdd"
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
	// Lanes holds the visible catalog projects in order, including empty
	// ones, followed by the Unassigned lane when it has cards.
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

// Cell is the cards of one lane in one column, oldest first.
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

// CardDetail is a visible card with the display names of its lane and column.
type CardDetail struct {
	Card
	ProjectName string `json:"projectName"`
	ColumnName  string `json:"columnName"`
}

// Card returns the card with id if the board shows it, and ErrCardNotFound
// otherwise.
func (s *Store) Card(ctx context.Context, id string) (CardDetail, error) {
	b, err := s.Read(ctx)
	if err != nil {
		return CardDetail{}, err
	}
	for _, lane := range b.Lanes {
		for _, cell := range lane.Cells {
			for _, card := range cell.Cards {
				if card.ID == id {
					return CardDetail{Card: card, ProjectName: lane.Name, ColumnName: columnNames[cell.Column]}, nil
				}
			}
		}
	}
	return CardDetail{}, fmt.Errorf("card %q: %w", id, ErrCardNotFound)
}

// Read returns the current board. Archived cards and cards of hidden projects
// are left out of cells and counts.
func (s *Store) Read(ctx context.Context) (Board, error) {
	var b Board
	err := s.locked(ctx, func(c catalog) error {
		projects, err := c.projects(ctx)
		if err != nil {
			return err
		}
		stored, err := s.cards.ListCards(ctx, bdd.ListOptions{All: true})
		if err != nil {
			return err
		}
		b = assemble(projects, stored)
		return nil
	})
	return b, err
}

func assemble(projects []Project, stored []bdd.Card) Board {
	slices.SortFunc(stored, func(a, b bdd.Card) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
	})

	known := map[string]bool{}
	for _, p := range projects {
		known[p.Slug] = true
	}

	bySlug := map[string][]Card{}
	for _, record := range stored {
		if slices.Contains(record.Labels, archivedLabel) {
			continue
		}
		card := Card{
			ID:          record.ID,
			Column:      columnOf(record),
			Title:       record.Title,
			Description: record.Description,
		}
		// A label naming no catalog project leaves the card unassigned.
		for _, label := range record.Labels {
			if slug, ok := strings.CutPrefix(label, projectPrefix); ok && known[slug] {
				card.Project = slug
				break
			}
		}
		bySlug[card.Project] = append(bySlug[card.Project], card)
	}

	b := Board{Lanes: []Lane{}}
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
	for _, p := range projects {
		if !p.Hidden {
			addLane(Lane{Slug: p.Slug, Name: p.Label, Hint: p.Hint, Color: p.Color})
		}
	}
	if len(bySlug[""]) > 0 {
		addLane(Lane{Name: Unassigned})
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
