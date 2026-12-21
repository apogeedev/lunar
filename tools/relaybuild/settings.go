package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// settings are the caller's own -tags and -overlay for a build of Lunar. The
// scripts pass both flags to go build, which then ignores those in GOFLAGS. The
// relays themselves are built without them.
type settings struct {
	tags    []string
	replace map[string]string // absolute paths; an empty value deletes the file
}

// callerSettings reads GOFLAGS, from the environment or "go env -w".
func callerSettings(checkout string) (settings, error) {
	cmd := exec.Command("go", "env", "GOFLAGS")
	cmd.Dir = checkout
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		return settings{}, fmt.Errorf("go env GOFLAGS: %w", err)
	}
	return parseSettings(checkout, strings.TrimSpace(string(out)))
}

func parseSettings(checkout, goflags string) (settings, error) {
	var s settings
	fields, err := splitFlags(goflags)
	if err != nil {
		return s, err
	}
	overlay := ""
	for _, field := range fields { // the last one of a name counts, as in go
		name, value, _ := strings.Cut(field, "=")
		switch strings.TrimPrefix(strings.TrimPrefix(name, "-"), "-") {
		case "tags":
			// go also takes the older list with spaces.
			s.tags = strings.FieldsFunc(value, func(r rune) bool { return strings.ContainsRune(", \t\r\n'\"", r) })
		case "overlay":
			overlay = value
		}
	}
	if overlay != "" {
		s.replace, err = readOverlay(checkout, overlay)
	}
	return s, err
}

// splitFlags splits GOFLAGS as go does: at spaces, except in a field that is
// quoted as a whole. There are no escapes.
func splitFlags(s string) ([]string, error) {
	const space = " \t\r\n"
	var fields []string
	for s = strings.TrimLeft(s, space); s != ""; s = strings.TrimLeft(s, space) {
		if quote := s[0]; quote == '\'' || quote == '"' {
			field, rest, ok := strings.Cut(s[1:], string(quote))
			if !ok {
				return nil, errors.New("GOFLAGS has an unterminated quote")
			}
			fields, s = append(fields, field), rest
			continue
		}
		end := strings.IndexAny(s, space)
		if end < 0 {
			end = len(s)
		}
		fields, s = append(fields, s[:end]), s[end:]
	}
	return fields, nil
}

// readOverlay reads the caller's overlay file. Paths in it, and its own, are
// relative to the checkout, where the scripts run go build. One that replaces
// anything where the relays go is refused, as only one of the two could count.
func readOverlay(checkout, file string) (map[string]string, error) {
	absolute := func(path string) string {
		if filepath.IsAbs(path) {
			return filepath.Clean(path)
		}
		return filepath.Join(checkout, path)
	}
	data, err := os.ReadFile(absolute(file))
	if err != nil {
		return nil, fmt.Errorf("the -overlay in GOFLAGS: %w", err)
	}
	var overlay struct{ Replace map[string]string }
	if err := json.Unmarshal(data, &overlay); err != nil {
		return nil, fmt.Errorf("the -overlay in GOFLAGS, %s: %w", file, err)
	}
	relays := filepath.Join(checkout, filepath.FromSlash(embedDir))
	replace := map[string]string{}
	for from, to := range overlay.Replace {
		path := absolute(from)
		if from == "" {
			return nil, fmt.Errorf("the -overlay in GOFLAGS, %s, replaces a file without a name", file)
		}
		if within(path, relays) || within(relays, path) {
			return nil, fmt.Errorf("the -overlay in GOFLAGS, %s, replaces %s, where this build puts the Linux relays; to use other relays, set LUNAR_RELAY_ASSETS when Lunar runs", file, from)
		}
		if _, ok := replace[path]; ok {
			return nil, fmt.Errorf("the -overlay in GOFLAGS, %s, replaces %s twice", file, path)
		}
		if to != "" {
			to = absolute(to)
		}
		replace[path] = to
	}
	return replace, nil
}

// within reports whether path is dir or in it. Both are absolute and clean.
func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// mergeTags adds the caller's tags to a build's own, for -tags.
func mergeTags(own string, caller []string) string {
	tags := strings.Split(own, ",")
	for _, tag := range caller {
		if !slices.Contains(tags, tag) {
			tags = append(tags, tag)
		}
	}
	return strings.Join(tags, ",")
}
