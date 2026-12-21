//go:build !relayassets

package relayassets

import "io/fs"

// embedded is nil in a build without the relays, such as a bare go build, and
// in the Mac app, which has them in its resources.
func embedded() fs.FS { return nil }
