package gitattributes

import (
	"strings"
)

func (s *MatcherSuite) TestMatcher_Match() {
	lines := []string{
		"[attr]binary -diff -merge -text",
		"**/middle/v[uo]l?ano binary text eol=crlf",
		"volcano -eol",
		"foobar diff merge text eol=lf foo=bar",
	}

	ma, err := ReadAttributes(strings.NewReader(strings.Join(lines, "\n")), nil, true)
	s.NoError(err)

	m := NewMatcher(ma)
	results, matched := m.Match([]string{"head", "middle", "vulkano"}, nil)

	s.True(matched)
	s.True(results["binary"].IsSet())
	s.True(results["diff"].IsUnset())
	s.True(results["merge"].IsUnset())
	s.True(results["text"].IsSet())
	s.Equal("crlf", results["eol"].Value())
}

func (s *MatcherSuite) TestMatcher_MatchBuiltinBinaryMacro() {
	lines := []string{
		"*.png binary",
	}

	ma, err := ReadAttributes(strings.NewReader(strings.Join(lines, "\n")), nil, true)
	s.NoError(err)

	m := NewMatcher(ma)
	results, matched := m.Match([]string{"logo.png"}, nil)

	s.True(matched)
	s.True(results["binary"].IsSet())
	s.True(results["diff"].IsUnset())
	s.True(results["merge"].IsUnset())
	s.True(results["text"].IsUnset())
}

func (s *MatcherSuite) TestMatcher_MatchBuiltinBinaryMacroOverride() {
	// A macro declared in the attributes file replaces the built-in one, so
	// the file's definition of "binary" has to be the one that gets expanded.
	lines := []string{
		"*.png binary",
		"[attr]binary -diff",
	}

	ma, err := ReadAttributes(strings.NewReader(strings.Join(lines, "\n")), nil, true)
	s.NoError(err)

	m := NewMatcher(ma)
	results, matched := m.Match([]string{"logo.png"}, nil)

	s.True(matched)
	s.True(results["binary"].IsSet())
	s.True(results["diff"].IsUnset())
	s.NotContains(results, "merge")
	s.NotContains(results, "text")
}

func (s *MatcherSuite) TestMatcher_MatchNegatedBinaryMacro() {
	// A negated macro reference is not a macro use, so it does not expand:
	// git reports only "binary: unset" for "*.png -binary".
	ma, err := ReadAttributes(strings.NewReader("*.png -binary"), nil, true)
	s.NoError(err)

	results, matched := NewMatcher(ma).Match([]string{"logo.png"}, nil)

	s.True(matched)
	s.True(results["binary"].IsUnset())
	s.NotContains(results, "diff")
	s.NotContains(results, "merge")
	s.NotContains(results, "text")

	// The same holds for the "unspecified" form, which git reports as
	// "binary: unspecified" and nothing else.
	ma, err = ReadAttributes(strings.NewReader("*.png !binary"), nil, true)
	s.NoError(err)

	results, matched = NewMatcher(ma).Match([]string{"logo.png"}, nil)

	s.True(matched)
	s.True(results["binary"].IsUnspecified())
	s.NotContains(results, "diff")
}
