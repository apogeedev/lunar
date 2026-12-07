package runs

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
)

func TestLatestPageHoldsStreamedMessagesWhole(t *testing.T) {
	ctx := context.Background()
	m, err := Open(ctx, t.TempDir(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	run, _, err := m.store.reserve(ctx, Spec{CardID: "c", Cwd: filepath.Clean("/"), Runtime: "fixture"}, "", "s")
	if err != nil {
		t.Fatal(err)
	}
	for i, payload := range []string{
		`{"id":"done","text":"x"}`,                               // 1
		`{"id":"tmp","delta":"a","partial":true}`,                // 2
		`{"id":"other","delta":"b","partial":true}`,              // 3
		`{"id":"m","replaces":"tmp","delta":"c","partial":true}`, // 4
		`{"id":"other","delta":"d","partial":true}`,              // 5
		`{"id":"m","delta":"e","partial":true}`,                  // 6
		`{"id":"last","text":"y"}`,                               // 7
	} {
		if _, _, err := m.Append(ctx, run.ID, fmt.Sprint(i), "message", json.RawMessage(payload)); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		page        Page
		first, last int64
	}{
		{Page{Limit: 1}, 7, 7},
		// m reaches back to the id it replaced, and so past "other".
		{Page{Limit: 2}, 2, 7},
		{Page{Before: 4, Limit: 1}, 3, 3},
		{Page{Before: 6, Limit: 1}, 2, 5},
		{Page{After: new(int64(5)), Limit: 1}, 6, 6},
	} {
		got, err := m.Events(ctx, run.ID, c.page)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != int(c.last-c.first+1) || got[0].Seq != c.first || got[len(got)-1].Seq != c.last {
			t.Errorf("page %+v = %d events from %d, want %d..%d", c.page, len(got), got[0].Seq, c.first, c.last)
		}
	}
}
