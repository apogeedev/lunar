package desktop

import (
	"crypto/sha256"
	"fmt"
)

// InstanceID is the single-instance key of the app for an installation, which
// Options.Instance names. It depends on that and on nothing else, so that a
// second launch finds the first whichever board is selected or running, and
// production, development and each fixture have keys of their own.
func InstanceID(instance string) string {
	return fmt.Sprintf("lunar-%x", sha256.Sum256([]byte(instance)))[:30]
}
