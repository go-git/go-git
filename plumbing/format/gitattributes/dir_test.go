package gitattributes

import (
	"os"
	"strconv"
	"testing"

	"github.com/go-git/go-billy/v6"
	"github.com/go-git/go-billy/v6/memfs"
	"github.com/go-git/go-billy/v6/util"
	"github.com/stretchr/testify/suite"
)

type MatcherSuite struct {
	suite.Suite
}

func TestMatcherSuite(t *testing.T) {
	t.Parallel()
	suite.Run(t, new(MatcherSuite))
}

const globalAttributes = "# IntelliJ\n.idea/** text\n*.iml -text\n"

func (s *MatcherSuite) globalPaths(fs billy.Filesystem) (config, attributes string) {
	s.T().Helper()
	home, err := os.UserHomeDir()
	s.Require().NoError(err)
	return fs.Join(home, gitconfigFile), fs.Join(home, ".gitattributes_global")
}

func (s *MatcherSuite) writeFile(fs billy.Filesystem, path, content string) {
	s.T().Helper()
	s.Require().NoError(util.WriteFile(fs, path, []byte(content), 0o644))
}

func (s *MatcherSuite) TestDir_ReadPatterns() {
	fs := memfs.New()
	s.writeFile(fs, ".gitattributes", "vendor/g*/** foo=bar\n")
	s.writeFile(fs, "vendor/.gitattributes", "github.com/** -foo\n")
	s.Require().NoError(fs.MkdirAll("another", os.ModePerm))
	s.Require().NoError(fs.MkdirAll("vendor/github.com", os.ModePerm))
	s.Require().NoError(fs.MkdirAll("vendor/gopkg.in", os.ModePerm))

	ps, err := ReadPatterns(fs, nil)
	s.NoError(err)
	s.Len(ps, 2)

	m := NewMatcher(ps)
	results, _ := m.Match([]string{"vendor", "gopkg.in", "file"}, nil)
	s.Equal("bar", results["foo"].Value())

	results, _ = m.Match([]string{"vendor", "github.com", "file"}, nil)
	s.False(results["foo"].IsUnset())
}

func (s *MatcherSuite) TestDir_LoadGlobalPatterns() {
	fs := memfs.New()
	config, attributes := s.globalPaths(fs)
	s.writeFile(fs, config, "[core]\n\tattributesfile = "+strconv.Quote(attributes)+"\n")
	s.writeFile(fs, attributes, globalAttributes)

	ps, err := LoadGlobalPatterns(fs)
	s.NoError(err)
	s.Len(ps, 2)

	m := NewMatcher(ps)

	results, _ := m.Match([]string{"go-git.v4.iml"}, nil)
	s.True(results["text"].IsUnset())

	results, _ = m.Match([]string{".idea", "file"}, nil)
	s.True(results["text"].IsSet())
}

func (s *MatcherSuite) TestDir_LoadGlobalPatternsMissingGitconfig() {
	fs := memfs.New()
	_, attributes := s.globalPaths(fs)
	s.writeFile(fs, attributes, globalAttributes)

	ps, err := LoadGlobalPatterns(fs)
	s.NoError(err)
	s.Len(ps, 0)
}

func (s *MatcherSuite) TestDir_LoadGlobalPatternsMissingAttributesfile() {
	fs := memfs.New()
	config, attributes := s.globalPaths(fs)
	s.writeFile(fs, config, "[core]\n")
	s.writeFile(fs, attributes, globalAttributes)

	ps, err := LoadGlobalPatterns(fs)
	s.NoError(err)
	s.Len(ps, 0)
}

func (s *MatcherSuite) TestDir_LoadGlobalPatternsMissingGitattributes() {
	fs := memfs.New()
	config, attributes := s.globalPaths(fs)
	s.writeFile(fs, config, "[core]\n\tattributesfile = "+strconv.Quote(attributes)+"\n")

	ps, err := LoadGlobalPatterns(fs)
	s.NoError(err)
	s.Len(ps, 0)
}

func (s *MatcherSuite) TestDir_LoadSystemPatterns() {
	fs := memfs.New()
	s.writeFile(fs, systemFile, "[core]\n\tattributesfile = /etc/gitattributes_global\n")
	s.writeFile(fs, "/etc/gitattributes_global", globalAttributes)

	ps, err := LoadSystemPatterns(fs)
	s.NoError(err)
	s.Len(ps, 2)

	m := NewMatcher(ps)
	results, _ := m.Match([]string{"go-git.v4.iml"}, nil)
	s.True(results["text"].IsUnset())

	results, _ = m.Match([]string{".idea", "file"}, nil)
	s.True(results["text"].IsSet())
}
