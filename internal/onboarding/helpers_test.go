package onboarding

import (
	"encoding/json"
	"fmt"
	"testing"
)

func marshal(v any) (string, error) { b, err := json.Marshal(v); return string(b), err }

func fmtSscan(s string, pid *int) (int, error) { return fmt.Sscan(s, pid) }

func pidFromFile(t *testing.T, f string) int { t.Helper(); return pidFrom(t, f) }
