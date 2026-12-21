package remote

import (
	"encoding/json"
	"strings"
	"testing"
)

// Whatever Validate allows, and any output within the limit, fits a frame, also
// when JSON makes the most of it.
func TestBoardCommandsFitAFrame(t *testing.T) {
	args := BoardArgs{Args: []string{strings.Repeat("\x01", MaxBoardArgs)}, Stdin: make([]byte, MaxBoardInput)}
	if err := args.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, v := range map[string]any{"args": args, "result": BoardResult{Stdout: make([]byte, MaxBoardOutput)},
		"note":    BoardNote{Card: "c", Body: make([]byte, MaxBoardInput)},
		"context": BoardContext{Card: "c", Outputs: []BoardOutput{{Stdout: make([]byte, MaxBoardContext)}}}} {
		raw, err := json.Marshal(v)
		if err != nil || len(raw) > MaxFrameLimit-1024 {
			t.Errorf("%s: %d bytes, %v", name, len(raw), err)
		}
	}
	for name, bad := range map[string]BoardArgs{
		"arguments": {Args: []string{strings.Repeat("a", MaxBoardArgs), "b"}},
		"count":     {Args: make([]string, MaxBoardArgc+1)},
		"input":     {Stdin: make([]byte, MaxBoardInput+1)},
		"encoding":  {Args: []string{"note", "\xff"}},
	} {
		if bad.Validate() == nil {
			t.Errorf("%s: allowed", name)
		}
	}
}
