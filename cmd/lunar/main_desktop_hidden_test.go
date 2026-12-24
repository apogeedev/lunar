//go:build darwin && desktop && fixture && fixturehidden

package main

import "testing"

func TestHiddenStartupRequiresQADriver(t *testing.T) {
	if err := startDesktop(); err == nil || err.Error() != "hidden fixture requires a connected QA driver" {
		t.Fatalf("startDesktop without the QA driver = %v", err)
	}
}
