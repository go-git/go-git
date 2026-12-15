package gitignore

import "slices"

// Matcher defines a global multi-pattern matcher for gitignore patterns.
type Matcher interface {
	// Match reports whether path is excluded by the highest-priority matching
	// pattern. Path is an ordered sequence of logical path components. Patterns
	// created with ParsePattern match only paths beginning with their domain.
	// isDir reports whether the final path component is a directory. A
	// pattern ending in "/" matches a directory only. A file is excluded
	// when one of the directories above it is, whatever the patterns say
	// about the file.
	Match(path []string, isDir bool) bool
}

// NewMatcher constructs a new global matcher from patterns in increasing
// priority order. Match evaluates them from last to first and uses the first
// Exclude or Include result for each path, a directory above the path or the
// path itself. Generic settings files should come first, followed
// by the repository .gitignore, .gitignore files in successively deeper
// directories, and command-line arguments.
func NewMatcher(ps []Pattern) Matcher {
	return &matcher{patterns: ps}
}

type matcher struct {
	patterns []Pattern
}

func (m *matcher) Match(path []string, isDir bool) bool {
	for i := 1; i < len(path); i++ {
		if matchesItself(m.patterns, path[:i], true) {
			return true
		}
	}
	return matchesItself(m.patterns, path, isDir)
}

// matchesItself reports whether the highest-priority pattern matching path
// itself excludes it.
func matchesItself(patterns []Pattern, path []string, isDir bool) bool {
	for _, pat := range slices.Backward(patterns) {
		if p, ok := pat.(*pattern); ok {
			if match, kind := p.match(path, isDir); kind == matchExact {
				return match == Exclude
			}
			continue
		}
		if match := pat.Match(path, isDir); match > NoMatch {
			return match == Exclude
		}
	}
	return false
}
