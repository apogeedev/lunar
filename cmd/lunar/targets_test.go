package main

import (
	"context"
	"testing"

	"github.com/apogeedev/lunar/internal/runtimes"
)

func TestValidateTargetClaudeCatalog(t *testing.T) {
	var row runtimes.Row
	row.ID = "claude"
	row.Models.State = runtimes.ModelsReady
	row.Models.Items = []runtimes.Model{{Value: "sonnet", SupportedEffortLevels: []string{"low", "high"}}}
	check := validateTarget(func(context.Context) runtimes.Snapshot { return runtimes.Snapshot{Runtimes: []runtimes.Row{row}} }, nil)
	ctx := context.Background()
	for _, ok := range [][2]string{{"", ""}, {"sonnet", ""}, {"sonnet", "high"}} {
		if err := check(ctx, "claude", ok[0], ok[1]); err != nil {
			t.Errorf("%v refused: %v", ok, err)
		}
	}
	for _, bad := range [][2]string{{"gpt-5", ""}, {"sonnet", "max"}, {"", "high"}} {
		if check(ctx, "claude", bad[0], bad[1]) == nil {
			t.Errorf("%v accepted", bad)
		}
	}
	if check(ctx, "opencode", "anything", "") != nil {
		t.Error("opencode has no server catalog and checks only the runtime")
	}
}

func TestValidateTargetUnreadableCatalogAllows(t *testing.T) {
	row := runtimes.Row{ID: "claude"}
	row.Models.State = runtimes.ModelsNotProbed
	check := validateTarget(func(context.Context) runtimes.Snapshot { return runtimes.Snapshot{Runtimes: []runtimes.Row{row}} }, nil)
	if err := check(context.Background(), "claude", "sonnet", "high"); err != nil {
		t.Errorf("unverifiable catalog must not refuse the handoff: %v", err)
	}
}
