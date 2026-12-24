//go:build darwin && desktop && fixture && fixturehidden

package desktop

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/apogeedev/lunar/internal/notify"
	"github.com/wailsapp/wails/v3/pkg/application"
)

func TestHiddenFixturePolicy(t *testing.T) {
	if !HiddenFixture || activationPolicy() != application.ActivationPolicyAccessory {
		t.Fatal("hidden fixture must use accessory policy")
	}
	if err := PrepareFixture(); err == nil {
		t.Fatal("safeguards armed for an ordinary test executable")
	}
	menu := new(Host).menu("Lunar Fixture")
	if menu == nil || menu.ItemAt(0) != nil {
		t.Fatal("hidden fixture requires a non-nil empty menu")
	}
}

func TestHiddenHostDenialsAndShutdown(t *testing.T) {
	log, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	stderr := os.Stderr
	os.Stderr = log
	defer func() {
		os.Stderr = stderr
		log.Close()
	}()

	ctx := context.Background()
	opened := false
	h := newHost(Options{OpenURL: func(context.Context, string) error {
		opened = true
		return nil
	}})
	// No Wails app or window exists. A denial must precede native work.
	h.Activate()
	h.command("settings")(nil)
	if folder, err := h.ChooseFolder(ctx); folder != "" || err == nil {
		t.Fatalf("ChooseFolder = %q, %v", folder, err)
	}
	if err := h.OpenURL(ctx, "https://example.invalid"); !errors.Is(err, errOpen) || opened {
		t.Fatalf("OpenURL = %v, system opener ran = %v", err, opened)
	}
	n := h.Notifier()
	if permission, err := n.Permission(ctx); permission != notify.Unsupported || err != nil {
		t.Fatalf("Permission = %q, %v", permission, err)
	}
	if permission, err := n.Request(ctx); permission != "" || err == nil {
		t.Fatalf("Request = %q, %v", permission, err)
	}
	if err := n.Deliver(ctx, notify.Notice{}); err == nil {
		t.Fatal("notification delivery was allowed")
	}
	h.WithdrawNotifications("fixture-profile")
	lunarNotificationClicked(nil, nil)
	lunarProfileNotificationClicked(nil, nil, nil)
	ShowError("test startup error", "private detail")

	h.quit.saves = []func(context.Context) error{func(context.Context) error {
		return errors.New("test save failure")
	}}
	stopped := 0
	h.quit.stop = func() error {
		stopped++
		return errors.New("test shutdown failure")
	}
	if !h.shouldQuit() || stopped != 1 {
		t.Fatalf("save and shutdown failure must still quit after one stop, got %d stops", stopped)
	}

	output, err := os.ReadFile(log.Name())
	if err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"activate", "menu command", "choose folder", "open URL",
		"request notification permission", "deliver notification", "notification click",
		"test startup error", "save before quitting failed", "shutdown failed"} {
		if !strings.Contains(string(output), "hidden fixture: "+action+"\n") {
			t.Errorf("missing denial for %q in %s", action, output)
		}
	}
	if strings.Contains(string(output), "private detail") {
		t.Error("startup diagnostic exposed the private detail")
	}
}
