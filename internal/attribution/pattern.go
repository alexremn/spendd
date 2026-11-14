package attribution

import "strings"

// pattern is a compiled glob in which '*' matches any run of bytes, '/'
// included, and every other byte is literal.
type pattern struct {
	prefix   string
	suffix   string
	middle   []string
	wildcard bool
}

func compile(p string) pattern {
	parts := strings.Split(p, "*")
	if len(parts) == 1 {
		return pattern{prefix: p}
	}
	var middle []string
	for _, m := range parts[1 : len(parts)-1] {
		if m != "" {
			middle = append(middle, m)
		}
	}
	return pattern{prefix: parts[0], suffix: parts[len(parts)-1], middle: middle, wildcard: true}
}

// match reports whether p matches all of v. Leftmost placement of each middle
// part is optimal because a '*' on both sides of it absorbs whatever is
// skipped, so one forward scan suffices.
func (p pattern) match(v string) bool {
	if !p.wildcard {
		return v == p.prefix
	}
	if len(v) < len(p.prefix)+len(p.suffix) || !strings.HasPrefix(v, p.prefix) || !strings.HasSuffix(v, p.suffix) {
		return false
	}
	rest := v[len(p.prefix) : len(v)-len(p.suffix)]
	for _, m := range p.middle {
		i := strings.Index(rest, m)
		if i < 0 {
			return false
		}
		rest = rest[i+len(m):]
	}
	return true
}
