package sshtarget

// The Include matcher follows the glob(3) OpenSSH uses on both macOS and
// Linux (OpenBSD's, which portable OpenSSH bundles), not filepath.Match:
//
//   - names are compared byte by byte, as in the C locale;
//   - "\x" is a literal x, and a trailing "\" is a literal backslash;
//   - "[" with no unescaped "]" after its first member is a literal "[";
//   - only "!" negates a bracket expression; "^" is an ordinary member;
//   - the first member may be "]"; "-" is literal first, last, or escaped;
//   - "[:name:]" is a POSIX class over ASCII; an unknown class makes the
//     whole pattern match nothing; "[." and "[=" are not special;
//   - a range whose end is below its start matches nothing.
//
// Each path component is compiled on its own, since "/" separates them.

type globTokKind uint8

const (
	tokByte globTokKind = iota
	tokAny              // ?
	tokStar             // *
	tokSet              // [...]
)

type globTok struct {
	kind globTokKind
	b    byte
	set  *byteSet
}

// byteSet is a bracket expression: a bitmap of the 256 byte values it holds.
type byteSet struct {
	bits [4]uint64
	neg  bool
}

func (s *byteSet) add(lo, hi byte) {
	for c := int(lo); c <= int(hi); c++ {
		s.bits[c>>6] |= 1 << (c & 63)
	}
}

func (s *byteSet) has(c byte) bool {
	return (s.bits[c>>6]&(1<<(c&63)) != 0) != s.neg
}

// pchar is a pattern byte and whether a backslash protected it.
type pchar struct {
	c      byte
	quoted bool
}

func (p pchar) is(c byte) bool { return !p.quoted && p.c == c }

func unquote(pattern string) []pchar {
	out := make([]pchar, 0, len(pattern))
	for i := 0; i < len(pattern); i++ {
		if pattern[i] == '\\' && i+1 < len(pattern) {
			i++
			out = append(out, pchar{pattern[i], true})
			continue
		}
		out = append(out, pchar{pattern[i], pattern[i] == '\\'})
	}
	return out
}

// compileGlob compiles one path component. ok is false when the pattern can
// match nothing at all, as glob(3) returns no match for an unknown class.
func compileGlob(pattern string) (toks []globTok, ok bool) {
	p := unquote(pattern)
	for i := 0; i < len(p); i++ {
		switch {
		case p[i].is('*'):
			if len(toks) == 0 || toks[len(toks)-1].kind != tokStar {
				toks = append(toks, globTok{kind: tokStar})
			}
		case p[i].is('?'):
			toks = append(toks, globTok{kind: tokAny})
		case p[i].is('['):
			set, next, isSet, valid := compileSet(p, i+1)
			if !valid {
				return nil, false
			}
			if !isSet {
				toks = append(toks, globTok{kind: tokByte, b: '['})
				continue
			}
			toks = append(toks, globTok{kind: tokSet, set: set})
			i = next - 1
		default:
			toks = append(toks, globTok{kind: tokByte, b: p[i].c})
		}
	}
	return toks, true
}

// compileSet parses the bracket expression whose "[" is just before p[j]. It
// returns the set and the index after its "]". isSet is false when the "[" is
// literal; valid is false when the whole pattern matches nothing.
func compileSet(p []pchar, j int) (set *byteSet, next int, isSet, valid bool) {
	set = &byteSet{}
	if j < len(p) && p[j].is('!') {
		set.neg = true
		j++
	}
	// glob(3) looks for the closing "]" after the first member only.
	if j >= len(p) || !hasClose(p[j+1:]) {
		return nil, 0, false, true
	}
	c := p[j]
	j++
	for {
		if c.is('[') && j < len(p) && p[j].is(':') {
			classes := false
			for c.is('[') && j < len(p) && p[j].is(':') {
				name, after, found := className(p, j+1)
				if !found {
					break // this "[" is a member
				}
				if !addClass(set, name) {
					return nil, 0, false, false
				}
				classes = true
				if after >= len(p) {
					return nil, 0, false, false
				}
				c, j = p[after], after+1
			}
			if classes && c.is(']') {
				return set, j, true, true
			}
		}
		if j+1 < len(p) && p[j].is('-') && !p[j+1].is(']') {
			if c.c <= p[j+1].c {
				set.add(c.c, p[j+1].c)
			}
			j += 2
		} else {
			set.add(c.c, c.c)
		}
		if j >= len(p) {
			return nil, 0, false, false
		}
		c = p[j]
		j++
		if c.is(']') {
			return set, j, true, true
		}
	}
}

func hasClose(p []pchar) bool {
	for _, c := range p {
		if c.is(']') {
			return true
		}
	}
	return false
}

// className returns the name in "[:name:]" starting at p[j] and the index
// after its "]". found is false unless the first unescaped ":" is followed by
// an unescaped "]", as glob(3) requires.
func className(p []pchar, j int) (string, int, bool) {
	for k := j; k < len(p); k++ {
		if p[k].is(':') {
			if k+1 < len(p) && p[k+1].is(']') {
				name := make([]byte, 0, k-j)
				for _, c := range p[j:k] {
					name = append(name, c.c)
				}
				return string(name), k + 2, true
			}
			return "", 0, false
		}
	}
	return "", 0, false
}

func addClass(s *byteSet, name string) bool {
	var in func(c byte) bool
	switch name {
	case "alnum":
		in = func(c byte) bool { return isAlpha(c) || isDigit(c) }
	case "alpha":
		in = isAlpha
	case "blank":
		in = func(c byte) bool { return c == ' ' || c == '\t' }
	case "cntrl":
		in = func(c byte) bool { return c < 0x20 || c == 0x7f }
	case "digit":
		in = isDigit
	case "graph":
		in = func(c byte) bool { return c > ' ' && c < 0x7f }
	case "lower":
		in = func(c byte) bool { return c >= 'a' && c <= 'z' }
	case "print":
		in = func(c byte) bool { return c >= ' ' && c < 0x7f }
	case "punct":
		in = func(c byte) bool { return c > ' ' && c < 0x7f && !isAlpha(c) && !isDigit(c) }
	case "space":
		in = func(c byte) bool { return c == ' ' || (c >= '\t' && c <= '\r') }
	case "upper":
		in = func(c byte) bool { return c >= 'A' && c <= 'Z' }
	case "xdigit":
		in = func(c byte) bool { return isDigit(c) || (c|0x20 >= 'a' && c|0x20 <= 'f') }
	default:
		return false
	}
	for c := 0; c < 256; c++ {
		if in(byte(c)) {
			s.add(byte(c), byte(c))
		}
	}
	return true
}

func isAlpha(c byte) bool { return c|0x20 >= 'a' && c|0x20 <= 'z' }
func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// matchGlob reports whether name matches the compiled component, with the
// usual single-star backtracking.
func matchGlob(toks []globTok, name string) bool {
	ti, ni := 0, 0
	starT, starN := -1, 0
	for ni < len(name) || ti < len(toks) {
		if ti < len(toks) {
			t := toks[ti]
			switch t.kind {
			case tokStar:
				starT, starN = ti, ni
				ti++
				continue
			case tokAny:
				if ni < len(name) {
					ti, ni = ti+1, ni+1
					continue
				}
			case tokByte:
				if ni < len(name) && name[ni] == t.b {
					ti, ni = ti+1, ni+1
					continue
				}
			case tokSet:
				if ni < len(name) && t.set.has(name[ni]) {
					ti, ni = ti+1, ni+1
					continue
				}
			}
		}
		if starT >= 0 && starN < len(name) {
			starN++
			ti, ni = starT+1, starN
			continue
		}
		return false
	}
	return true
}

// startsWithDot reports whether the component's first token is a literal
// ".", which glob(3) requires before a name starting with "." can match.
func startsWithDot(toks []globTok) bool {
	return len(toks) > 0 && toks[0].kind == tokByte && toks[0].b == '.'
}
