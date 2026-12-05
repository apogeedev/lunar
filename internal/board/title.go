package board

import (
	"strings"

	"github.com/rivo/uniseg"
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
	cut, n, state := 0, 0, -1
	for rest := text; rest != ""; n++ {
		if n == MaxTitle {
			return strings.TrimRight(text[:cut], " ") + "…"
		}
		var cluster string
		cluster, rest, _, state = uniseg.FirstGraphemeClusterInString(rest, state)
		if n < MaxTitle-1 {
			cut += len(cluster)
		}
	}
	return text
}
