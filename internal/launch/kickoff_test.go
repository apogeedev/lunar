package launch

import (
	"strings"
	"testing"

	"github.com/apogeedev/lunar/internal/board"
)

// A remote agent is not told of a local workspace, and both are told the same of
// the card.
func TestKickoffsSayWhereTheBoardIs(t *testing.T) {
	card := board.CardDetail{}
	card.ID, card.ColumnName, card.Column = "lunar-100%d", "Draft", board.Draft
	local, remote := kickoff(card), RemoteKickoff(card)
	for _, text := range []string{local, remote} {
		for _, want := range []string{"on card lunar-100%d, in the Draft column.", `"bdd prime" and "bdd show lunar-100%d"`,
			"The card is a draft", "did not claim, move or close the card."} {
			if !strings.Contains(text, want) {
				t.Errorf("no %q in\n%s", want, text)
			}
		}
		if _, err := clean(text); err != nil || strings.Contains(text, "%!") {
			t.Errorf("%v in\n%s", err, text)
		}
	}
	if !strings.Contains(local, "BDD_WORKSPACE already selects") || strings.Contains(local, "remote") {
		t.Errorf("local:\n%s", local)
	}
	for _, want := range []string{"remote machine", "$LUNAR_BDD", "--stdin", "nothing was done", "do not write it again"} {
		if !strings.Contains(remote, want) {
			t.Errorf("no %q in\n%s", want, remote)
		}
	}
	if strings.Contains(remote, "BDD_WORKSPACE") {
		t.Errorf("remote:\n%s", remote)
	}
}
