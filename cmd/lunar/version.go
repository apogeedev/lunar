package main

import "runtime/debug"

// Version is Lunar's version, raised by hand. It is the only place that states
// it.
var Version = "2.2.3"

// buildCommit returns the abbreviated commit the running binary was built from,
// or "unknown" if the build recorded none.
func buildCommit() string {
	info, _ := debug.ReadBuildInfo()
	return commitOf(info)
}

func commitOf(info *debug.BuildInfo) string {
	if info != nil {
		for _, s := range info.Settings {
			if s.Key == "vcs.revision" && s.Value != "" {
				return s.Value[:min(7, len(s.Value))]
			}
		}
	}
	return "unknown"
}
