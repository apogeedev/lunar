//go:build relayassets

package relayassets

import (
	"embed"
	"io/fs"
)

// The bundle directory is not in the checkout. tools/build.sh and tools/dev.sh,
// which set this tag, add it with the -overlay file that tools/relay.sh writes.
//
//go:embed bundle
var bundle embed.FS

func embedded() fs.FS {
	sub, err := fs.Sub(bundle, "bundle")
	if err != nil {
		panic(err) // the name is a constant
	}
	return sub
}
