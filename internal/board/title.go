package board

import (
	"strings"

	"github.com/clipperhouse/uax29/v2/graphemes"
)

// MaxTitle is the longest title Title returns, in user-perceived characters
// (grapheme clusters), the ellipsis included.
const MaxTitle = 72

// Title derives a card title from a prompt: runs of whitespace become single
// spaces, and text longer than MaxTitle is cut and ends with an ellipsis. A
// blank prompt gives an empty title.
func Title(prompt string) string {
	text := strings.Join(strings.Fields(prompt), " ")
	// cut is the length in bytes of the first MaxTitle-1 characters.
	cut := 0
	clusters := graphemes.FromString(text)
	for n := 0; clusters.Next(); n++ {
		if n == MaxTitle {
			return strings.TrimRight(text[:cut], " ") + "…"
		}
		if n == MaxTitle-2 {
			cut = clusters.End()
		}
	}
	return text
}
