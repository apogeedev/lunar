package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"regexp"
	"sync"
	"testing"
	"time"
)

func switchTo(t *testing.T, c *coordinator, token, session, id string) *httptest.ResponseRecorder {
	t.Helper()
	return call(c, "POST", "/api/desktop/profiles/commands/switch", token, fmt.Sprintf(`{"id":%q}`, id), "X-Lunar-Session", session)
}

func TestSwitchGoesAToBToAAndStoresTheSelection(t *testing.T) {
	c, a, b := twoBoards(t)
	tokenA := shownToken(t, c)
	sessA := sessionOf(t, c, tokenA)

	// The page of the board shown is a no-op for its own board.
	rec := switchTo(t, c, tokenA, sessA, a.ID)
	var out struct {
		ID         string
		Changed    bool
		Generation uint64
	}
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &out) != nil || out.Changed {
		t.Fatalf("selecting the shown board: %d %s", rec.Code, rec.Body)
	}
	genA := out.Generation

	if rec := switchTo(t, c, tokenA, sessA, b.ID); rec.Code != 200 {
		t.Fatalf("A to B: %d %s", rec.Code, rec.Body)
	} else if json.Unmarshal(rec.Body.Bytes(), &out); !out.Changed || out.Generation != genA+1 {
		t.Fatalf("A to B: %s", rec.Body)
	}
	if got, _ := c.cat.Active(); got.ID != b.ID {
		t.Errorf("the stored selection is %q, want B", got.ID)
	}
	// The window's page now comes from B, with the profile and generation it is bound to.
	page := get(c, "/").Body.String()
	if m := regexp.MustCompile(`name="lunar-profile" content="([^"]+)"`).FindStringSubmatch(page); m == nil || m[1] != b.ID {
		t.Errorf("the page after the switch is not B's: %v", m)
	}
	if m := regexp.MustCompile(`name="lunar-generation" content="(\d+)"`).FindStringSubmatch(page); m == nil || m[1] != fmt.Sprint(genA+1) {
		t.Errorf("generation in the page: %v", m)
	}
	// The old page can neither switch again nor reach B.
	if rec := switchTo(t, c, tokenA, sessA, a.ID); rec.Code != 409 || errorCode(t, rec) != "stale_profile" {
		t.Errorf("the old page switching: %d %s", rec.Code, rec.Body)
	}
	tokenB := shownToken(t, c)
	sessB := sessionOf(t, c, tokenB)
	if rec := switchTo(t, c, tokenB, sessB, a.ID); rec.Code != 200 {
		t.Fatalf("B to A: %d %s", rec.Code, rec.Body)
	}
	if got, _ := c.cat.Active(); got.ID != a.ID {
		t.Errorf("the stored selection is %q, want A", got.ID)
	}
	// A again is another generation than the first page of A had.
	if rec := call(c, "GET", "/api/board", tokenA, ""); rec.Code != 409 {
		t.Errorf("the first page of A after A, B, A: %d", rec.Code)
	}
	// Both boards run still.
	for _, st := range c.Status() {
		if st.State != "running" {
			t.Errorf("%s is %s", st.Name, st.State)
		}
	}
}

func TestSwitchFailuresChangeNothing(t *testing.T) {
	c, a, b := twoBoards(t)
	token := shownToken(t, c)
	sess := sessionOf(t, c, token)
	for _, tc := range []struct {
		body string
		code int
		err  string
	}{
		{`{}`, 400, "invalid"}, {`not json`, 400, "invalid"}, {`{"id":"nope"}`, 404, "profile_not_found"},
	} {
		rec := call(c, "POST", "/api/desktop/profiles/commands/switch", token, tc.body, "X-Lunar-Session", sess)
		if rec.Code != tc.code || errorCode(t, rec) != tc.err {
			t.Errorf("%s: %d %s", tc.body, rec.Code, rec.Body)
		}
	}
	// A board in maintenance is not a destination.
	m, err := c.Quiesce(context.Background(), b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rec := switchTo(t, c, token, sess, b.ID); rec.Code != 409 && rec.Code != 503 {
		t.Errorf("into a board in maintenance: %d %s", rec.Code, rec.Body)
	}
	m.Resume()
	// Quitting.
	go c.Stop()
	<-c.stopped
	if rec := switchTo(t, c, token, sess, b.ID); rec.Code == 200 {
		t.Errorf("a switch while quitting: %d", rec.Code)
	}
	if got, _ := c.cat.Active(); got.ID != a.ID {
		t.Errorf("the stored selection moved to %q", got.ID)
	}
}

func TestOverlappingSelectionsCommitOnce(t *testing.T) {
	c, _, b := twoBoards(t)
	token := shownToken(t, c)
	sess := sessionOf(t, c, token)
	third, err := c.Add(context.Background(), "Third")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i, id := range []string{b.ID, third.ID} {
		wg.Go(func() { codes[i] = switchTo(t, c, token, sess, id).Code })
	}
	wg.Wait()
	ok := 0
	for _, code := range codes {
		if code == 200 {
			ok++
		} else if code != 409 {
			t.Errorf("unexpected %v", codes)
		}
	}
	if ok != 1 {
		t.Errorf("both pages of one generation committed: %v", codes)
	}
}

// A maintenance asked for during the storing of the selection waits for the
// activation, and so cannot leave the board shown in maintenance.
func TestMaintenanceDuringSelectionWaitsForTheCommit(t *testing.T) {
	c, _, b := twoBoards(t)
	token := shownToken(t, c)
	sess := sessionOf(t, c, token)
	asked := make(chan struct{})
	quiesced := make(chan error, 1)
	c.beforeSelect = func() {
		go func() {
			close(asked)
			m, err := c.Quiesce(context.Background(), b.ID)
			if err == nil {
				defer m.Resume()
			}
			quiesced <- err
		}()
		<-asked
		time.Sleep(50 * time.Millisecond) // the maintenance has reached its mark
		select {
		case <-quiesced:
			t.Error("the maintenance marked the board while it was being activated")
		default:
		}
	}
	if rec := switchTo(t, c, token, sess, b.ID); rec.Code != 200 {
		t.Fatalf("switch: %d %s", rec.Code, rec.Body)
	}
	if err := <-quiesced; err != nil {
		t.Fatalf("the maintenance after the commit: %v", err)
	}
	if got, _ := c.cat.Active(); got.ID != b.ID {
		t.Errorf("selection %q", got.ID)
	}
}
