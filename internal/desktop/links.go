package desktop

import (
	"context"
	"errors"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const (
	pageOrigin = originScheme + "://" + originHost

	openTimeout = 10 * time.Second
	maxLink     = 8 << 10
)

var (
	errLink = errors.New("not a link that may be opened outside Lunar")
	// What the opener reports can quote the link, and that of a sign-in is
	// private.
	errOpen = errors.New("the system could not open the link")
)

// externalURL returns address in the form to hand to the system: a web address
// without credentials, or a mail one that only fills in text. Everything else is
// refused, as the system would start whichever app has claimed the scheme.
func externalURL(address string) (string, error) {
	u, err := url.Parse(address)
	if err != nil || len(address) > maxLink || strings.ContainsFunc(address, func(r rune) bool { return r <= ' ' || r == 0x7f }) {
		return "", errLink
	}
	switch u.Scheme {
	case "https", "http":
		if u.Hostname() == "" || u.User != nil {
			return "", errLink
		}
	case "mailto":
		query, err := url.ParseQuery(u.RawQuery)
		if err != nil || u.Opaque == "" {
			return "", errLink
		}
		for name := range query {
			switch strings.ToLower(name) {
			case "to", "cc", "bcc", "subject", "body":
			default: // some mail apps attach a file that a link names
				return "", errLink
			}
		}
	default:
		return "", errLink
	}
	return u.String(), nil
}

// navigation is what a frame of the window asks to load, and where.
type navigation struct {
	url      string
	origin   string // of the asking frame, as scheme://host
	fromMain bool   // the asking frame is the main one
	// The main frame or a new window is to show it. With neither, another frame.
	toMain, toNew bool
	clicked       bool // a link was followed, rather than a script or a redirect
}

// links decides what the window loads, and passes links on to the system.
type links struct {
	run  func(ctx context.Context, address string) error // hands it to the system
	warn func(error)
}

// decide reports whether the window itself may load n, which only its own page
// may be. A link that the page opens in a new window goes to the system instead.
// It does not wait for that.
func (l *links) decide(n navigation) bool {
	if n.toMain && allowedNavigation(n.url) {
		return true
	}
	if n.toNew && n.clicked && n.fromMain && n.origin == pageOrigin {
		go func() {
			if err := l.open(context.Background(), n.url); err != nil {
				l.warn(err)
			}
		}()
	}
	return false
}

// open opens a link outside the app, if it is one that externalURL takes. Its
// errors do not contain the address.
func (l *links) open(ctx context.Context, address string) error {
	external, err := externalURL(address)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, openTimeout)
	defer cancel()
	if l.run(ctx, external) != nil {
		return errOpen
	}
	return nil
}

var routePattern = regexp.MustCompile(`^#[\w.%=&-]{1,300}$`)

// Route returns where in the app its page is, such as /#conversation=<card>, from
// the page's address. It is empty for any other address: the page's means nothing
// outside the app, and nothing else belongs in a report.
func Route(address string) string {
	rest, ok := strings.CutPrefix(address, pageOrigin+"/")
	if !ok || rest != "" && !routePattern.MatchString(rest) {
		return ""
	}
	return "/" + rest
}
