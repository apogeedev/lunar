package board

import (
	"strings"
	"testing"
)

func TestTitle(t *testing.T) {
	// One character each, made of several code points.
	family := "👨‍👩‍👧‍👦"
	accent := "é"
	// A consonant, virama, consonant conjunct (Unicode rule GB9c).
	conjunct := "क्ष"
	x := func(n int) string { return strings.Repeat("x", n) }
	for _, tc := range []struct{ prompt, want string }{
		{"", ""},
		{" \n\t  ", ""},
		{"Short", "Short"},
		{"  Fix\r\n\n the\t\tboard  ", "Fix the board"},
		{x(72), x(72)},
		{x(73), x(71) + "…"},
		{x(70) + " yz", x(70) + "…"},
		{strings.Repeat(family, 72), strings.Repeat(family, 72)},
		{strings.Repeat(family, 73), strings.Repeat(family, 71) + "…"},
		{strings.Repeat(conjunct, 72), strings.Repeat(conjunct, 72)},
		{strings.Repeat(conjunct, 73), strings.Repeat(conjunct, 71) + "…"},
		{strings.Repeat(accent, 73), strings.Repeat(accent, 71) + "…"},
	} {
		if got := Title(tc.prompt); got != tc.want {
			t.Errorf("Title(%q) = %q, want %q", tc.prompt, got, tc.want)
		}
	}
}
