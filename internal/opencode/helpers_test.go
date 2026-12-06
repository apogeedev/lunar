package opencode

import (
	"encoding/json"
	"fmt"
)

func fmtSscan(s string, pid *int) (int, error) { return fmt.Sscan(s, pid) }
func jsonOf(v any) (string, error)             { b, err := json.Marshal(v); return string(b), err }
