//go:build !liveweb || production

package main

import (
	"net/http"
	"testing"
)

// The page comes from the executable, wherever it runs.
func TestEmbeddedPageNeedsNoCheckout(t *testing.T) {
	t.Chdir(t.TempDir())
	app := testApplication(t, t.TempDir(), testOptions(t))
	want, err := webFiles.ReadFile("web/board.js")
	if err != nil {
		t.Fatal(err)
	}
	if rec := ask(app, "GET", "/board.js", "", ""); rec.Code != http.StatusOK || rec.Body.String() != string(want) {
		t.Errorf("board.js: status %d, %d bytes", rec.Code, rec.Body.Len())
	}
}
