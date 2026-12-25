package desktopstate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func open(t *testing.T, root string) *Store {
	t.Helper()
	s, err := Open(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestLauncherRecordRoundTrip(t *testing.T) {
	const local = `"folderId":2,"runtime":"codex","models":{"codex":{"model":"local","effort":"low"}}`
	const first = `"m1":{"runtime":"claude","models":{"claude":{"model":"first","effort":"high"}}}`
	const second = `"m2":{"runtime":"codex","models":{"codex":{"model":"second","effort":"medium"}}}`
	for _, step := range []struct {
		name, value string
	}{
		{"legacy", "{" + local + "}"},
		{"add local", `{"folderId":1,"runtime":"","models":{},"remote":null}`},
		{"select local", "{" + local + `,"remote":null}`},
		{"select remote before readiness", "{" + local + `,"remote":{"kind":"remote","machine":"m1","target":"t1"},"machines":{"m1":{}}}`},
		{"first remote", "{" + local + `,"remote":{"kind":"remote","machine":"m1","target":"t1"},"machines":{` + first + "}}"},
		{"second remote", "{" + local + `,"remote":{"kind":"remote","machine":"m2","target":"t2"},"machines":{` + first + "," + second + "}}"},
		{"return local", "{" + local + `,"remote":null,"machines":{` + first + "," + second + "}}"},
	} {
		t.Run(step.name, func(t *testing.T) {
			ctx, root := context.Background(), t.TempDir()
			s := open(t, root)
			page, _ := openPage(t, s)
			if err := s.Save(ctx, change(page, 1, Choices, "", step.value)); err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			_, found := openPage(t, open(t, root))
			if got, want := found["launch/"], strings.Replace(step.value, `,"remote":null`, "", 1); got != want {
				t.Errorf("reopened %s, want %s", got, want)
			}
		})
	}
}

func openPage(t *testing.T, s *Store) (int64, map[string]string) {
	t.Helper()
	page, records, err := s.OpenPage(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]string{}
	for _, r := range records {
		found[string(r.Kind)+"/"+r.ID] = string(r.Value)
	}
	return page, found
}

func change(page, seq int64, kind Kind, id, value string) Change {
	return Change{Record: Record{Kind: kind, ID: id, Value: []byte(value)}, Page: page, Seq: seq}
}

func TestRecordsAreStoredWhenSaveReturns(t *testing.T) {
	ctx, root := context.Background(), t.TempDir()
	s := open(t, root)
	page, found := openPage(t, s)
	if len(found) != 0 {
		t.Fatalf("a new store has %v", found)
	}
	want := map[string]string{
		"launch/":       `{"folderId":3,"runtime":"codex","models":{"codex":{"model":"m","effort":"high"}}}`,
		"draft/lunar-1": `{"text":"two\n lines","rev":"r1","pending":[{"key":"k","rev":"r1","run":"run1"}]}`,
		"card/":         `{"text":"for Unassigned"}`,
		"card/atlas":    `{"text":"for Atlas"}`,
		"bug-report/":   `{"text":"it broke"}`,
		"lane/":         `{"collapsed":true}`,
		"lane/atlas":    `{"collapsed":true}`,
	}
	seq := int64(0)
	for key, value := range want {
		kind, id, _ := strings.Cut(key, "/")
		seq++
		if err := s.Save(ctx, change(page, seq, Kind(kind), id, value)); err != nil {
			t.Fatalf("%s: %v", key, err)
		}
	}
	if err := s.Save(ctx, change(page, seq+1, CardText, "gone", `{"text":"x"}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(ctx, change(page, seq+2, CardText, "gone", `null`)); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(ctx, change(page, seq+3, Lane, "gone", `{"collapsed":true}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(ctx, change(page, seq+4, Lane, "gone", `null`)); err != nil {
		t.Fatal(err)
	}
	// Read by another connection while the first is still open, as after a crash.
	if _, found = openPage(t, open(t, root)); fmt.Sprint(found) != fmt.Sprint(want) {
		t.Errorf("found %v, want %v", found, want)
	}
}

func TestOnlyTheNewestPageSavesAndInOrder(t *testing.T) {
	ctx := context.Background()
	s := open(t, t.TempDir())
	if err := s.Save(ctx, change(0, 1, BugReport, "", `{"text":"x"}`)); !errors.Is(err, ErrStale) {
		t.Errorf("without a page: %v", err)
	}
	first, _ := openPage(t, s)
	for _, step := range []struct {
		seq  int64
		text string
		want error
	}{{2, "newer", nil}, {1, "late", ErrStale}, {2, "repeated", ErrStale}} {
		if err := s.Save(ctx, change(first, step.seq, BugReport, "", `{"text":"`+step.text+`"}`)); !errors.Is(err, step.want) {
			t.Errorf("%s: %v", step.text, err)
		}
	}
	second, found := openPage(t, s)
	if found["bug-report/"] != `{"text":"newer"}` {
		t.Errorf("found %v", found)
	}
	if err := s.Save(ctx, change(first, 9, BugReport, "", `null`)); !errors.Is(err, ErrStale) {
		t.Errorf("from the earlier page: %v", err)
	}
	if err := s.Save(ctx, change(second, 1, BugReport, "", `null`)); err != nil {
		t.Error(err)
	}
}

func TestInvalidRecordsAreRefused(t *testing.T) {
	ctx := context.Background()
	s := open(t, t.TempDir())
	page, _ := openPage(t, s)
	many := strings.TrimSuffix(strings.Repeat(`{"key":"k","rev":"r"},`, maxPending+1), ",")
	for i, tc := range []struct {
		kind      Kind
		id, value string
		want      error
	}{
		{"notifications", "", `{"input":true}`, ErrInvalid},
		{"../board", "x", `{"text":"x"}`, ErrInvalid},
		{Draft, "", `{"text":"x"}`, ErrInvalid},
		{Choices, "x", `{}`, ErrInvalid},
		{BugReport, "x", `{"text":"x"}`, ErrInvalid},
		{CardText, "a\nb", `{"text":"x"}`, ErrInvalid},
		{CardText, strings.Repeat("a", maxName+1), `{"text":"x"}`, ErrInvalid},
		{CardText, "a", `{"text":3}`, ErrInvalid},
		{CardText, "a", `{"text":"x","more":1}`, ErrInvalid},
		{CardText, "a", `{"text":"x"}{}`, ErrInvalid},
		{Lane, "a", `{"collapsed":true,"more":1}`, ErrInvalid},
		{Lane, "a", `{"collapsed":false}`, ErrInvalid},
		{Lane, "a", `{}`, ErrInvalid},
		{Draft, "a", `{"text":"x","pending":[{"rev":"r"}]}`, ErrInvalid},
		{Draft, "a", `{"text":"x","pending":[` + many + `]}`, ErrInvalid},
		{Choices, "", `{"folderId":"1"}`, ErrInvalid},
		{Choices, "", `{"remote":[]}`, ErrInvalid},
		{Choices, "", `{"remote":{"kind":"local","machine":"m1","target":"t1"}}`, ErrInvalid},
		{Choices, "", `{"remote":{"kind":"remote","machine":"m1"}}`, ErrInvalid},
		{Choices, "", `{"remote":{"kind":"remote","machine":"m1","target":"t1","trusted":true}}`, ErrInvalid},
		{Choices, "", `{"machines":{"":{}}}`, ErrInvalid},
		{Choices, "", `{"machines":{"m1":null}}`, ErrInvalid},
		{Choices, "", `{"machines":{"m1":{"runtime":1}}}`, ErrInvalid},
		{Choices, "", `{"machines":{"m1":{"models":{"codex":{"effort":"high","extra":true}}}}}`, ErrInvalid},
		{Choices, "", `{"machines":{"m1":{"runtime":"` + strings.Repeat("a", maxChoices) + `"}}}`, ErrTooLarge},
		{Choices, "", `{"runtime":"` + strings.Repeat("a", maxChoices) + `"}`, ErrTooLarge},
		{CardText, "a", `{"text":"` + strings.Repeat("a", MaxText+1) + `"}`, ErrTooLarge},
	} {
		if err := s.Save(ctx, change(page, int64(i+1), tc.kind, tc.id, tc.value)); !errors.Is(err, tc.want) {
			t.Errorf("%d, %s: %v, want %v", i, tc.kind, err, tc.want)
		}
	}
	if err := s.Save(ctx, change(page, 100, CardText, "a", `{"text":"`+strings.Repeat("a", MaxText)+`"}`)); err != nil {
		t.Errorf("text at the limit: %v", err)
	}
	if _, found := openPage(t, s); len(found) != 1 {
		t.Errorf("%d records stored", len(found))
	}
}

func TestAFullStoreStillTakesSmallerValuesAndDeletions(t *testing.T) {
	ctx := context.Background()
	s := open(t, t.TempDir())
	page, _ := openPage(t, s)
	if err := s.Save(ctx, change(page, 1, CardText, "a", `{"text":"long text"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO records VALUES ('card', 'big', ?, '{"text":"x"}')`, maxAllBytes-30); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(ctx, change(page, 2, CardText, "b", `{"text":"more than is left there"}`)); !errors.Is(err, ErrTooLarge) {
		t.Errorf("over the limit: %v", err)
	}
	if err := s.Save(ctx, change(page, 3, CardText, "a", `{"text":"short"}`)); err != nil {
		t.Errorf("a smaller value: %v", err)
	}
	if err := s.Save(ctx, change(page, 4, CardText, "a", "")); err != nil {
		t.Errorf("a deletion: %v", err)
	}
}

func TestFailedWriteIsReportedAndKeepsTheOldValue(t *testing.T) {
	ctx := context.Background()
	s := open(t, t.TempDir())
	page, _ := openPage(t, s)
	if err := s.Save(ctx, change(page, 1, Draft, "c", `{"text":"old"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`PRAGMA query_only = ON`); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(ctx, change(page, 2, Draft, "c", `{"text":"new"}`)); err == nil || errors.Is(err, ErrStale) {
		t.Errorf("write: %v", err)
	}
	if err := s.Save(ctx, change(page, 3, Draft, "c", "")); err == nil {
		t.Error("deletion succeeded")
	}
	if _, err := s.db.Exec(`PRAGMA query_only = OFF`); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(ctx, change(page, 4, Draft, "c", `{"text":"new"}`)); err != nil {
		t.Errorf("repeated: %v", err)
	}
}

func TestADamagedRecordLeavesTheOthers(t *testing.T) {
	root := t.TempDir()
	s := open(t, root)
	if _, err := s.db.Exec(`INSERT INTO records VALUES ('card', 'bad', 1, '{'), ('card', 'good', 1, '{"text":"x"}')`); err != nil {
		t.Fatal(err)
	}
	if _, found := openPage(t, s); len(found) != 1 || found["card/good"] == "" {
		t.Errorf("found %v", found)
	}
}

func TestNotificationsAreApartFromRecords(t *testing.T) {
	ctx, root := context.Background(), t.TempDir()
	s := open(t, root)
	if prefs, err := s.Notifications(ctx); err != nil || prefs != (Notifications{}) {
		t.Errorf("defaults %+v, %v", prefs, err)
	}
	want := Notifications{Finish: true}
	if err := s.SetNotifications(ctx, want); err != nil {
		t.Fatal(err)
	}
	if _, found := openPage(t, s); len(found) != 0 {
		t.Errorf("among the records: %v", found)
	}
	if prefs, err := open(t, root).Notifications(ctx); err != nil || prefs != want {
		t.Errorf("reopened %+v, %v", prefs, err)
	}
	if prefs, err := open(t, t.TempDir()).Notifications(ctx); err != nil || prefs != (Notifications{}) {
		t.Errorf("another root %+v, %v", prefs, err)
	}
}

func TestOpenRefusesABadRoot(t *testing.T) {
	ctx := context.Background()
	for _, root := range []string{"relative", "/tmp/a?b"} {
		if _, err := Open(ctx, root); !errors.Is(err, ErrInvalid) {
			t.Errorf("%q: %v", root, err)
		}
	}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "desktop"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, root); err == nil {
		t.Error("opened over a file")
	}
}
