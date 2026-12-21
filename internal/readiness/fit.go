package readiness

import (
	"encoding/json"

	"github.com/apogeedev/lunar/internal/remote"
)

// envelope is more than a reply's frame adds around its result, with the marks
// that Fit sets.
const envelope = 1 << 10

// Fit shortens r until a reply with it is a frame of at most maxFrame bytes, as
// JSON has it: escapes can make a text six times as long. It drops models, from
// the end of whichever list is longest at the time, then providers in the same
// way, and marks the lists it cut. Under the smallest limit that a peer may set,
// the paths may have to go as well. The states always stay.
func Fit(r *remote.Readiness, maxFrame int) {
	over := size(r) - (maxFrame - envelope)
	models, providers := make([]list, len(r.Runtimes)), make([]list, len(r.Runtimes))
	for i := range r.Runtimes {
		models[i], providers[i] = listOf(r.Runtimes[i].Models.Items), listOf(r.Runtimes[i].Auth.Providers)
	}
	over = cut(models, over)
	over = cut(providers, over)
	for i := range r.Runtimes {
		m, a := &r.Runtimes[i].Models, &r.Runtimes[i].Auth
		if n := len(models[i].sizes); n < len(m.Items) {
			m.Items, m.Truncated = m.Items[:n], true
		}
		if n := len(providers[i].sizes); n < len(a.Providers) {
			a.Providers, a.ProvidersTruncated = a.Providers[:n], true
		}
	}
	if over > 0 {
		for i := range r.Runtimes {
			r.Runtimes[i].Path = ""
		}
		for i := range r.Tools {
			r.Tools[i].Path = ""
		}
	}
}

// list has the encoded size of each item of a list.
type list struct {
	sizes []int
	total int
}

func listOf[T any](items []T) list {
	var l list
	for _, item := range items {
		n := size(item) + len(",")
		l.sizes = append(l.sizes, n)
		l.total += n
	}
	return l
}

// cut drops items until over bytes are gone, and returns what is left of over.
func cut(lists []list, over int) int {
	for over > 0 {
		longest := 0
		for i := range lists {
			if lists[i].total > lists[longest].total {
				longest = i
			}
		}
		if len(lists) == 0 || lists[longest].total == 0 {
			break
		}
		l := &lists[longest]
		last := len(l.sizes) - 1
		over -= l.sizes[last]
		l.total -= l.sizes[last]
		l.sizes = l.sizes[:last]
	}
	return over
}

func size(v any) int {
	b, _ := json.Marshal(v) // plain data, which always encodes
	return len(b)
}
