package runs

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
)

func TestLatestPageHoldsStreamedMessagesWhole(t *testing.T) {
	ctx := context.Background()
	m, err := Open(ctx, t.TempDir(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	run, _, err := m.store.reserve(ctx, Spec{CardID: "c", Cwd: filepath.Clean("/"), Runtime: "fixture"}, "", "s", nil, nil)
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

func TestPageBringsTheEarlierEventsOfItsItems(t *testing.T) {
	ctx := context.Background()
	m, err := Open(ctx, t.TempDir(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	run, _, err := m.store.reserve(ctx, Spec{CardID: "c", Cwd: filepath.Clean("/"), Runtime: "fixture"}, "", "s", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i, e := range [][2]string{
		{"notice", `{"text":"-"}`},                // 1
		{"message", `{"id":"x","delta":"a"}`},     // 2
		{"tool_call", `{"id":"x","name":"Read"}`}, // 3: a tool, not message x
		{"tool_result", `{"id":"y"}`},             // 4
		{"request", `{"id":"q"}`},                 // 5
		{"notice", `{"text":"-"}`},                // 6
		{"tool_result", `{"id":"x"}`},             // 7
		{"tool_call", `{"id":"y"}`},               // 8
		{"resolved", `{"id":"q"}`},                // 9
		{"message", `{"id":"x","delta":"b"}`},     // 10
	} {
		if _, _, err := m.Append(ctx, run.ID, fmt.Sprint(i), e[0], json.RawMessage(e[1])); err != nil {
			t.Fatal(err)
		}
	}
	after := func(seq, from int64) Page { return Page{After: &seq, From: from, Limit: 1} }
	for _, c := range []struct {
		page Page
		want []int64
	}{
		{Page{Before: 8, Limit: 1}, []int64{3, 4, 5, 6, 7}}, // a result brings its call
		// A call brings its earlier result, and what that stretch touches in turn.
		{Page{Before: 9, Limit: 1}, []int64{3, 4, 5, 6, 7, 8}},
		{Page{Before: 6, Limit: 1}, []int64{5}},
		{after(9, 6), []int64{2, 3, 4, 5, 10}}, // what is lacking before From, then the new
		{after(9, 2), []int64{10}},             // nothing already held
		{after(6, 6), []int64{3, 4, 5, 7}},
	} {
		got, err := m.Events(ctx, run.ID, c.page)
		if err != nil {
			t.Fatal(err)
		}
		var seqs []int64
		for _, ev := range got {
			seqs = append(seqs, ev.Seq)
		}
		if !slices.Equal(seqs, c.want) {
			t.Errorf("page %+v = %v, want %v", c.page, seqs, c.want)
		}
	}
}
