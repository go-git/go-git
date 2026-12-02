package gitattributes

import "slices"

// Matcher defines a global multi-pattern matcher for gitattributes patterns
type Matcher interface {
	// Match matches patterns in the order of priorities.
	Match(path, attributes []string) (map[string]Attribute, bool)
}

// MatcherOptions contains options for the Matcher.
type MatcherOptions struct{}

// NewMatcher constructs a new matcher. Patterns must be given in the order of
// increasing priority. That is the most generic settings files first, then the
// content of the repo .gitattributes, then content of .gitattributes down the
// path.
//
// The stack is used as it is given, without a copy, so it must not change
// afterwards. The matcher itself does not change once built, so it can be
// shared between goroutines.
func NewMatcher(stack []MatchAttribute) Matcher {
	m := &matcher{
		stack: stack,
		macros: map[string][]Attribute{
			"binary": {
				attribute{name: "diff", state: attributeUnset},
				attribute{name: "merge", state: attributeUnset},
				attribute{name: "text", state: attributeUnset},
			},
		},
	}

	for _, line := range stack {
		if line.Pattern == nil && line.Name != "" {
			m.macros[line.Name] = line.Attributes
		}
	}

	return m
}

// matcher holds the stack as it was given, which is not copied, so it must not
// change while the matcher is in use, and the macro definitions in it, where a
// definition given later replaces an earlier one.
type matcher struct {
	stack  []MatchAttribute
	macros map[string][]Attribute
}

// Match returns the attributes of path, or only those named in attributes
// when it is not empty, and whether any line applies to path. An attribute
// that a line gives the state unspecified is returned as such, while one no
// line names is left out.
//
// The statement of the highest priority decides an attribute: a later line
// beats an earlier one, and a later attribute beats an earlier one on the same
// line. A macro that is set stands in place of the attributes it expands to,
// which lose to anything of higher priority, so the lines are walked from the
// highest priority down and each name is decided by the first statement that
// names it.
//
// The attributes still to be read are kept on a stack of slices, the
// definition of a macro being pushed where the macro is met, so the depth of
// macros inside macros costs heap, one slice header for each name decided,
// and no call stack. A name is decided before its macro is expanded, which
// ends cycles between macros.
func (m *matcher) Match(path, attributes []string) (map[string]Attribute, bool) {
	decided := make(map[string]Attribute, len(attributes)+4)
	matched := false
	undecided := func(name string) bool {
		_, ok := decided[name]
		return !ok
	}
	var pending [][]Attribute

	for i := len(m.stack) - 1; i >= 0; i-- {
		line := &m.stack[i]
		if line.Pattern == nil || !line.Pattern.Match(path) {
			continue
		}

		matched = true
		pending = append(pending[:0], line.Attributes)
		for len(pending) > 0 {
			top := &pending[len(pending)-1]
			if len(*top) == 0 {
				pending = pending[:len(pending)-1]
				continue
			}

			attr := (*top)[len(*top)-1]
			*top = (*top)[:len(*top)-1]
			if attr == nil {
				continue
			}
			name := attr.Name()
			if _, ok := decided[name]; ok {
				continue
			}

			decided[name] = attr
			if definition := m.macros[name]; attr.IsSet() && len(definition) > 0 {
				pending = append(pending, definition)
			}
		}

		if len(attributes) > 0 && !slices.ContainsFunc(attributes, undecided) {
			break
		}
	}

	if len(attributes) == 0 {
		return decided, matched
	}

	results := make(map[string]Attribute, len(attributes))
	for _, name := range attributes {
		if attr, ok := decided[name]; ok {
			results[name] = attr
		}
	}

	return results, matched
}
