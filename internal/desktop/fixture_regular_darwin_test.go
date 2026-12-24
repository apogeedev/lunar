//go:build darwin && desktop && (!fixture || !fixturehidden)

package desktop

import (
	"testing"

	"github.com/wailsapp/wails/v3/pkg/application"
)

func TestRegularFixturePolicy(t *testing.T) {
	if HiddenFixture || activationPolicy() != application.ActivationPolicyRegular {
		t.Fatal("ordinary desktop builds must use regular activation policy")
	}
	if err := PrepareFixture(); err != nil {
		t.Fatal(err)
	}
}
