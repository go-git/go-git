package gitignore

import (
	"strings"
)

// MatchResult defines outcomes of a match, no match, exclusion or inclusion.
type MatchResult int

const (
	// NoMatch defines the no match outcome of a match check
	NoMatch MatchResult = iota
	// Exclude defines an exclusion of a file as a result of a match check
	Exclude
	// Include defines an explicit inclusion of a file as a result of a match check
	Include
)

const (
	inclusionPrefix = "!"
	zeroToManyDirs  = "**"
	patternDirSep   = "/"
)

// Pattern defines a single gitignore pattern.
type Pattern interface {
	// Match reports how the pattern applies to path. Path is an ordered sequence
	// of logical path components. Patterns created with ParsePattern match only
	// paths beginning with their domain. isDir reports whether the final path
	// component is a directory. For a pattern ending in "/", isDir only
	// restricts a match at the candidate endpoint; descendants of a matched
	// directory may still match.
	Match(path []string, isDir bool) MatchResult
}

type pattern struct {
	domain    []string
	pattern   []string
	inclusion bool
	dirOnly   bool
	isGlob    bool
}

// ParsePattern parses a gitignore pattern string into a Pattern. The domain is
// an ordered prefix of logical path components that scopes the pattern.
// Matching applies to the components after that prefix. A nil or empty domain
// applies the pattern without a prefix.
//
// ReadPatterns uses the path of the directory containing a .gitignore file as
// its domain. When the filesystem is rooted at a repository, that path is
// repository-relative.
func ParsePattern(p string, domain []string) Pattern {
	// storing domain, copy it to ensure it isn't changed externally
	domain = append([]string(nil), domain...)
	res := pattern{domain: domain}

	if strings.HasPrefix(p, inclusionPrefix) {
		res.inclusion = true
		p = p[1:]
	}

	p = trimTrailingSpaces(p)

	if strings.HasSuffix(p, patternDirSep) {
		res.dirOnly = true
		p = p[:len(p)-1]
	}

	if strings.Contains(p, patternDirSep) {
		res.isGlob = true
	}

	res.pattern = strings.Split(p, patternDirSep)

	// Like git, read a segment made only of three or more asterisks as "**".
	// A trailing one in a directory-only rule is left alone: "**" there would
	// stop matching files below the directory, which "*" still does.
	for i, seg := range res.pattern {
		if res.dirOnly && i == len(res.pattern)-1 {
			break
		}
		if len(seg) > len(zeroToManyDirs) && strings.Trim(seg, "*") == "" {
			res.pattern[i] = zeroToManyDirs
		}
	}

	return &res
}

func (p *pattern) Match(path []string, isDir bool) MatchResult {
	res, _ := p.match(path, isDir)
	return res
}

// matchKind tells how a pattern relates to a path it matches.
type matchKind int

const (
	matchNone matchKind = iota
	// matchBelow means the pattern matches a directory above the path, and
	// the path lies inside it.
	matchBelow
	// matchExact means the pattern matches the path itself.
	matchExact
)

// match is Match, and also reports whether the pattern matches the path
// itself or only a directory above it.
func (p *pattern) match(path []string, isDir bool) (MatchResult, matchKind) {
	if len(path) <= len(p.domain) {
		return NoMatch, matchNone
	}
	for i, e := range p.domain {
		if path[i] != e {
			return NoMatch, matchNone
		}
	}

	path = path[len(p.domain):]
	var kind matchKind
	if p.isGlob {
		kind = p.globMatch(path, isDir)
	} else {
		kind = p.simpleNameMatch(path, isDir)
	}
	switch {
	case kind == matchNone:
		return NoMatch, matchNone
	case p.inclusion:
		return Include, kind
	}
	return Exclude, kind
}

// matchSegment reports whether name, one path component, matches glob, one
// component of a gitignore pattern. Neither contains a '/'. The whole of
// name has to match the whole of glob, byte for byte:
//
//   - '*' matches any run of bytes, an empty one included;
//   - '?' matches any single byte;
//   - a bracket expression matches one byte out of its set;
//   - '\' makes the byte after it literal;
//   - any other byte matches itself.
//
// A glob that ends in a lone '\' or holds a malformed bracket expression
// matches nothing.
//
// brackets caches the bracket expressions of glob; the caller owns it and
// resets it before reusing it for another glob.
//
// Only the latest '*' is ever reconsidered. When the rest of the glob
// fails, that '*' takes one more byte and the rest is tried again; an
// earlier '*' taking more could only hide bytes the later one is free to
// skip anyway. The work is therefore bounded by len(glob) * len(name),
// however many '*' the glob has.
func matchSegment(glob, name string, brackets *bracketCache) bool {
	var (
		g, n = 0, 0 // next byte of glob and of name
		// resumeG is the glob position after the latest '*', or -1 before
		// the first one; resumeN is where in name its current attempt
		// started.
		resumeG, resumeN = -1, 0
	)

	for {
		if g < len(glob) && glob[g] == '*' {
			g++
			if g == len(glob) {
				return true
			}
			resumeG, resumeN = g, n
			continue
		}
		if n == len(name) {
			// Nothing is left for a '*' to give back.
			return g == len(glob)
		}

		matched, width := false, 1
		if g < len(glob) {
			switch glob[g] {
			case '?':
				matched = true
			case '[':
				set := brackets.get(glob, g)
				if set.malformed {
					return false
				}
				matched, width = set.has(name[n]), set.end-g+1
			case '\\':
				if g+1 == len(glob) {
					return false
				}
				matched, width = glob[g+1] == name[n], 2
			default:
				matched = glob[g] == name[n]
			}
		}
		if matched {
			g += width
			n++
			continue
		}

		if resumeG < 0 {
			return false
		}
		resumeN++
		g, n = resumeG, resumeN
	}
}

// bracketSet is one bracket expression of a pattern, read once: the bytes
// it accepts as a 256-bit set with negation already applied, and where it
// ends. A malformed expression accepts nothing, and neither does the
// pattern segment it is part of.
type bracketSet struct {
	accept    [4]uint64
	end       int // index of the closing ']'
	malformed bool
}

func (b *bracketSet) add(ch byte) { b.accept[ch>>6] |= 1 << (ch & 63) }

// addRange adds every byte from lo to hi. A range written backwards holds
// nothing.
func (b *bracketSet) addRange(lo, hi byte) {
	if lo > hi {
		return
	}
	first, last := int(lo)>>6, int(hi)>>6
	for i := first; i <= last; i++ {
		m := ^uint64(0)
		if i == first {
			m &= ^uint64(0) << (lo & 63)
		}
		if i == last {
			m &= ^uint64(0) >> (63 - hi&63)
		}
		b.accept[i] |= m
	}
}

func (b *bracketSet) has(ch byte) bool { return b.accept[ch>>6]&(1<<(ch&63)) != 0 }

// inlineBrackets is how many bracket expressions a cache holds before it
// reaches for a map. Patterns with no more brackets than this match without
// allocating, which covers everything an ignore file realistically contains.
const inlineBrackets = 4

// bracketCache memoizes bracketSets by the offset of their '[' in the
// pattern. Offsets are compared in order because there are at most
// inlineBrackets of them before the map takes over.
type bracketCache struct {
	offsets  [inlineBrackets]int
	sets     [inlineBrackets]bracketSet
	n        int
	overflow map[int]*bracketSet
}

// reset drops everything cached, leaving the cache ready for a different
// pattern. Entries at or above n are never read, so nothing needs clearing.
func (c *bracketCache) reset() {
	c.n = 0
	c.overflow = nil
}

// get returns the set for the bracket opening at p[start], reading the
// bracket the first time it is asked for.
func (c *bracketCache) get(p string, start int) *bracketSet {
	for i := range c.n {
		if c.offsets[i] == start {
			return &c.sets[i]
		}
	}
	if b, ok := c.overflow[start]; ok {
		return b
	}
	if c.n < len(c.offsets) {
		i := c.n
		c.offsets[i] = start
		c.n++
		readBracket(&c.sets[i], p, start)
		return &c.sets[i]
	}
	b := new(bracketSet)
	readBracket(b, p, start)
	if c.overflow == nil {
		c.overflow = make(map[int]*bracketSet, 1)
	}
	c.overflow[start] = b
	return b
}

// readBracket reads the bracket expression that starts at p[start] into b.
//
// After the '[' an optional '!' or '^' negates the expression. Its members
// run up to the next ']', except that a ']' in first position is a member
// itself. A member is a byte, "\" and the byte it makes literal, a range
// "a-z", or a class such as "[:digit:]".
//
// The expression is malformed when p ends before the closing ']', when a
// "\" has nothing to escape, or when a class name is not known.
func readBracket(b *bracketSet, p string, start int) {
	// b stays malformed, and empty, until the closing bracket is reached.
	*b = bracketSet{malformed: true}
	var set bracketSet

	i := start + 1
	negated := i < len(p) && (p[i] == '!' || p[i] == '^')
	if negated {
		i++
	}

	// rangeFrom is the member a following '-' would extend into a range,
	// or -1 after a range or a class, which have no single byte to offer.
	rangeFrom := -1
	// nextClose is the first ']' at or after the last "[:" looked at.
	nextClose := -1
	for first := i; i < len(p); i++ {
		ch := p[i]
		switch {
		case ch == ']' && i > first:
			if negated {
				for w := range set.accept {
					set.accept[w] = ^set.accept[w]
				}
			}
			set.end = i
			*b = set
			return

		case ch == '-' && rangeFrom >= 0 && i+1 < len(p) && p[i+1] != ']':
			// Whatever follows the '-' is the upper end, a '[' included;
			// only an escape is looked into.
			i++
			to := p[i]
			if to == '\\' {
				if i++; i == len(p) {
					return
				}
				to = p[i]
			}
			set.addRange(byte(rangeFrom), to)
			rangeFrom = -1
			continue

		case ch == '[' && i+1 < len(p) && p[i+1] == ':':
			// "[:" opens a class only if a ":" of its own stands before
			// the next ']'. Otherwise the '[' is an ordinary member.
			if nextClose < i+2 {
				// The search only ever moves forward, so a bracket is read
				// in time linear in its length however many "[:" it holds.
				nextClose = len(p)
				if at := strings.IndexByte(p[i+2:], ']'); at >= 0 {
					nextClose = i + 2 + at
				}
			}
			if nextClose == len(p) {
				// No ']' is left, so the expression is never closed.
				return
			}
			if nextClose > i+2 && p[nextClose-1] == ':' {
				class, known := posixClasses[p[i+2:nextClose-1]]
				if !known {
					return
				}
				for w := range set.accept {
					set.accept[w] |= class[w]
				}
				i = nextClose
				rangeFrom = -1
				continue
			}

		case ch == '\\':
			if i++; i == len(p) {
				return
			}
			ch = p[i]
		}

		set.add(ch)
		rangeFrom = int(ch)
	}
}

// posixClasses holds the bytes of each [:name:] character class a bracket
// expression may contain. Only ASCII is classified: no byte with the high
// bit set belongs to any class.
var posixClasses = buildPOSIXClasses()

func buildPOSIXClasses() map[string][4]uint64 {
	members := map[string]func(ch byte) bool{
		"alnum": func(ch byte) bool { return isASCIIAlpha(ch) || isASCIIDigit(ch) },
		"alpha": isASCIIAlpha,
		"blank": func(ch byte) bool { return ch == ' ' || ch == '\t' },
		"cntrl": func(ch byte) bool { return ch < 0x20 || ch == 0x7f },
		"digit": isASCIIDigit,
		"graph": func(ch byte) bool { return ch > ' ' && ch < 0x7f },
		"lower": func(ch byte) bool { return ch >= 'a' && ch <= 'z' },
		"print": func(ch byte) bool { return ch >= ' ' && ch < 0x7f },
		"punct": isASCIIPunct,
		// Git leaves vertical tab and form feed out of [:space:].
		"space": func(ch byte) bool { return ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' },
		"upper": func(ch byte) bool { return ch >= 'A' && ch <= 'Z' },
		"xdigit": func(ch byte) bool {
			return isASCIIDigit(ch) || (ch >= 'a' && ch <= 'f') || (ch >= 'A' && ch <= 'F')
		},
	}

	classes := make(map[string][4]uint64, len(members))
	for name, isMember := range members {
		var set [4]uint64
		for c := range 256 {
			if isMember(byte(c)) {
				set[c>>6] |= 1 << (c & 63)
			}
		}
		classes[name] = set
	}
	return classes
}

func isASCIIAlpha(ch byte) bool {
	return (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z')
}

func isASCIIDigit(ch byte) bool {
	return ch >= '0' && ch <= '9'
}

func isASCIIPunct(ch byte) bool {
	return (ch >= '!' && ch <= '/') ||
		(ch >= ':' && ch <= '@') ||
		(ch >= '[' && ch <= '`') ||
		(ch >= '{' && ch <= '~')
}

func (p *pattern) simpleNameMatch(path []string, isDir bool) matchKind {
	var brackets bracketCache
	last := len(path) - 1
	if matchSegment(p.pattern[0], path[last], &brackets) && (isDir || !p.dirOnly) {
		return matchExact
	}
	for _, name := range path[:last] {
		if matchSegment(p.pattern[0], name, &brackets) {
			return matchBelow
		}
	}
	return matchNone
}

// globMatch matches a pattern that holds a "/" against path. The pattern has
// to cover the leading components of path: whatever is left over lies below
// a matched directory.
//
// A "**" splits the pattern into runs of segments. Each run has to match as
// many consecutive components, the first run at the start of path and every
// later one wherever it first fits behind the run before it. The first fit
// is enough: what follows a run is the end of the pattern or another "**",
// and neither does worse for having more of the path left. A run is tried
// at most once per component, so the work stays within the number of
// segments times the number of components.
func (p *pattern) globMatch(path []string, isDir bool) matchKind {
	var brackets bracketCache
	// cached is the segment whose bracket expressions brackets holds.
	cached := -1
	afterDoubleStar := false
	for i := 0; i < len(p.pattern); {
		if p.pattern[i] == "" {
			if i > 0 {
				// Only the first empty segment anchors a pattern at the root.
				return matchNone
			}
			i++
			continue
		}
		if p.pattern[i] == zeroToManyDirs {
			if i == len(p.pattern)-1 {
				// A trailing "**" matches the entries below whatever the
				// earlier segments consumed, and not the directory they
				// consumed: one of its entries may be re-included by a later
				// pattern, which could not happen once the directory itself
				// is excluded. In a directory-only pattern the entry itself
				// has to be a directory; a file two or more components down
				// is only inside one that matches.

				switch {
				case len(path) == 0:
					return matchNone
				case isDir || !p.dirOnly:
					return matchExact
				case len(path) > 1:
					return matchBelow
				}
				return matchNone
			}
			afterDoubleStar = true
			i++
			continue
		}
		// A segment that holds "**" next to other bytes, such as "foo**", is
		// an ordinary glob of its run.

		end := i + 1
		for end < len(p.pattern) && p.pattern[end] != zeroToManyDirs && p.pattern[end] != "" {
			end++
		}
		run := p.pattern[i:end]

		start := 0
		for ; ; start++ {
			if start+len(run) > len(path) {
				return matchNone
			}
			fits := true
			for j, glob := range run {
				if cached != i+j {
					brackets.reset()
					cached = i + j
				}
				if !matchSegment(glob, path[start+j], &brackets) {
					fits = false
					break
				}
			}
			if fits {
				break
			}
			if !afterDoubleStar {
				return matchNone
			}
		}
		path = path[start+len(run):]
		afterDoubleStar = false
		i = end
	}

	// What is left of path lies inside the directory the pattern matched. A
	// directory-only pattern that used up the whole path has matched its last
	// component, which then has to be a directory.
	switch {
	case len(path) > 0:
		return matchBelow
	case isDir || !p.dirOnly:
		return matchExact
	}
	return matchNone
}

// trimTrailingSpaces drops the spaces that end a pattern line. A backslash
// in front of them keeps the first one, as in "a\ ", unless that backslash
// is itself escaped: in "a\\ " the two backslashes pair up and the space
// goes. So the first trailing space stays exactly when an odd number of
// backslashes stands before it.
func trimTrailingSpaces(p string) string {
	end := len(p)
	for end > 0 && p[end-1] == ' ' {
		end--
	}
	if end == len(p) {
		return p
	}

	backslashes := 0
	for backslashes < end && p[end-1-backslashes] == '\\' {
		backslashes++
	}
	if backslashes%2 == 1 {
		end++
	}
	return p[:end]
}
