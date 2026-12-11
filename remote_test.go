package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-billy/v6/memfs"
	"github.com/go-git/go-billy/v6/osfs"
	"github.com/go-git/go-billy/v6/util"
	fixtures "github.com/go-git/go-git-fixtures/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	"github.com/go-git/go-git/v6/config"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/cache"
	formatcfg "github.com/go-git/go-git/v6/plumbing/format/config"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/plumbing/protocol"
	"github.com/go-git/go-git/v6/plumbing/protocol/capability"
	"github.com/go-git/go-git/v6/plumbing/protocol/packp"
	"github.com/go-git/go-git/v6/plumbing/storer"
	"github.com/go-git/go-git/v6/storage"
	"github.com/go-git/go-git/v6/storage/filesystem"
	"github.com/go-git/go-git/v6/storage/memory"
	"github.com/go-git/go-git/v6/utils/trace"
)

type RemoteSuite struct {
	BaseSuite
}

func TestRemoteSuite(t *testing.T) {
	t.Parallel()
	suite.Run(t, new(RemoteSuite))
}

func (s *RemoteSuite) TestFetchInvalidEndpoint() {
	r := NewRemote(nil, &config.RemoteConfig{Name: "foo", URLs: []string{"http://\\"}})
	err := r.Fetch(&FetchOptions{RemoteName: "foo"})
	s.ErrorContains(err, "invalid character")
}

func (s *RemoteSuite) TestFetchNonExistentEndpoint() {
	r := NewRemote(nil, &config.RemoteConfig{Name: "foo", URLs: []string{"ssh://non-existent/foo.git"}})
	err := r.Fetch(&FetchOptions{})
	s.NotNil(err)
}

func (s *RemoteSuite) TestFetchInvalidSchemaEndpoint() {
	r := NewRemote(nil, &config.RemoteConfig{Name: "foo", URLs: []string{"qux://foo"}})
	err := r.Fetch(&FetchOptions{})
	s.ErrorContains(err, "unsupported scheme")
}

func (s *RemoteSuite) TestFetchOverriddenEndpoint() {
	r := NewRemote(nil, &config.RemoteConfig{Name: "foo", URLs: []string{"http://perfectly-valid-url.example.com"}})
	err := r.Fetch(&FetchOptions{RemoteURL: "http://\\"})
	s.ErrorContains(err, "invalid character")
}

func (s *RemoteSuite) TestFetchInvalidFetchOptions() {
	r := NewRemote(nil, &config.RemoteConfig{Name: "foo", URLs: []string{"qux://foo"}})
	invalid := config.RefSpec("^*$ñ")
	err := r.Fetch(&FetchOptions{RefSpecs: []config.RefSpec{invalid}})
	s.ErrorIs(err, config.ErrRefSpecMalformedSeparator)
}

func (s *RemoteSuite) TestFetchWildcard() {
	r := NewRemote(memory.NewStorage(), &config.RemoteConfig{
		URLs: []string{s.GetBasicLocalRepositoryURL()},
	})

	s.testFetch(r, &FetchOptions{
		RefSpecs: []config.RefSpec{
			config.RefSpec("+refs/heads/*:refs/remotes/origin/*"),
		},
	}, []*plumbing.Reference{
		plumbing.NewReferenceFromStrings("refs/remotes/origin/master", "6ecf0ef2c2dffb796033e5a02219af86ec6584e5"),
		plumbing.NewReferenceFromStrings("refs/remotes/origin/branch", "e8d3ffab552895c19b9fcf7aa264d277cde33881"),
		plumbing.NewReferenceFromStrings("refs/tags/v1.0.0", "6ecf0ef2c2dffb796033e5a02219af86ec6584e5"),
	})
}

func (s *RemoteSuite) TestFetchExactSHA1() {
	r := NewRemote(memory.NewStorage(), &config.RemoteConfig{
		URLs: []string{"https://github.com/git-fixtures/basic.git"},
	})

	s.testFetch(r, &FetchOptions{
		RefSpecs: []config.RefSpec{
			config.RefSpec("35e85108805c84807bc66a02d91535e1e24b38b9:refs/heads/foo"),
		},
	}, []*plumbing.Reference{
		plumbing.NewReferenceFromStrings("refs/heads/foo", "35e85108805c84807bc66a02d91535e1e24b38b9"),
	})
}

func (s *RemoteSuite) TestFetchExactSHA1_NotSupported() {
	// The client-side exact-SHA1 gate (ErrExactSHA1NotSupported) only applies
	// to v0/v1, where the server must advertise allow-*-sha1-in-want. Protocol
	// v2's fetch command accepts any "want <oid>", so there is no unsupported
	// case to assert there; pin this to v0.
	st := memory.NewStorage()
	cfg, err := st.Config()
	s.Require().NoError(err)
	cfg.Protocol.Version = protocol.V0
	s.Require().NoError(st.SetConfig(cfg))

	r := NewRemote(st, &config.RemoteConfig{
		URLs: []string{s.GetBasicLocalRepositoryURL()},
	})

	err = r.Fetch(&FetchOptions{
		RefSpecs: []config.RefSpec{
			config.RefSpec("35e85108805c84807bc66a02d91535e1e24b38b9:refs/heads/foo"),
		},
	})

	s.ErrorIs(err, ErrExactSHA1NotSupported)
}

func (s *RemoteSuite) TestFetchWildcardTags() {
	r := NewRemote(memory.NewStorage(), &config.RemoteConfig{
		URLs: []string{s.GetLocalRepositoryURL(fixtures.ByTag("tags").One())},
	})

	s.testFetch(r, &FetchOptions{
		RefSpecs: []config.RefSpec{
			config.RefSpec("+refs/heads/*:refs/remotes/origin/*"),
		},
		Tags: AllTags,
	}, []*plumbing.Reference{
		plumbing.NewReferenceFromStrings("refs/remotes/origin/master", "f7b877701fbf855b44c0a9e86f3fdce2c298b07f"),
		plumbing.NewReferenceFromStrings("refs/tags/annotated-tag", "b742a2a9fa0afcfa9a6fad080980fbc26b007c69"),
		plumbing.NewReferenceFromStrings("refs/tags/tree-tag", "152175bf7e5580299fa1f0ba41ef6474cc043b70"),
		plumbing.NewReferenceFromStrings("refs/tags/commit-tag", "ad7897c0fb8e7d9a9ba41fa66072cf06095a6cfc"),
		plumbing.NewReferenceFromStrings("refs/tags/blob-tag", "fe6cb94756faa81e5ed9240f9191b833db5f40ae"),
		plumbing.NewReferenceFromStrings("refs/tags/lightweight-tag", "f7b877701fbf855b44c0a9e86f3fdce2c298b07f"),
	})
}

func (s *RemoteSuite) TestFetch() {
	r := NewRemote(memory.NewStorage(), &config.RemoteConfig{
		URLs: []string{s.GetLocalRepositoryURL(fixtures.ByTag("tags").One())},
	})

	s.testFetch(r, &FetchOptions{
		RefSpecs: []config.RefSpec{
			config.RefSpec("+refs/heads/master:refs/remotes/origin/master"),
		},
	}, []*plumbing.Reference{
		plumbing.NewReferenceFromStrings("refs/remotes/origin/master", "f7b877701fbf855b44c0a9e86f3fdce2c298b07f"),
	})
}

func (s *RemoteSuite) TestFetchToNewBranch() {
	r := NewRemote(memory.NewStorage(), &config.RemoteConfig{
		URLs: []string{s.GetLocalRepositoryURL(fixtures.ByTag("tags").One())},
	})

	s.testFetch(r, &FetchOptions{
		RefSpecs: []config.RefSpec{
			// qualified branch to unqualified branch
			"refs/heads/master:foo",
			// unqualified branch to unqualified branch
			"+master:bar",
			// unqualified tag to unqualified branch
			config.RefSpec("tree-tag:tree-tag"),
			// unqualified tag to qualified tag
			config.RefSpec("+commit-tag:refs/tags/renamed-tag"),
		},
	}, []*plumbing.Reference{
		plumbing.NewReferenceFromStrings("refs/heads/foo", "f7b877701fbf855b44c0a9e86f3fdce2c298b07f"),
		plumbing.NewReferenceFromStrings("refs/heads/bar", "f7b877701fbf855b44c0a9e86f3fdce2c298b07f"),
		plumbing.NewReferenceFromStrings("refs/heads/tree-tag", "152175bf7e5580299fa1f0ba41ef6474cc043b70"),
		plumbing.NewReferenceFromStrings("refs/tags/tree-tag", "152175bf7e5580299fa1f0ba41ef6474cc043b70"),
		plumbing.NewReferenceFromStrings("refs/tags/renamed-tag", "ad7897c0fb8e7d9a9ba41fa66072cf06095a6cfc"),
		plumbing.NewReferenceFromStrings("refs/tags/commit-tag", "ad7897c0fb8e7d9a9ba41fa66072cf06095a6cfc"),
	})
}

func (s *RemoteSuite) TestFetchToNewBranchWithAllTags() {
	r := NewRemote(memory.NewStorage(), &config.RemoteConfig{
		URLs: []string{s.GetLocalRepositoryURL(fixtures.ByTag("tags").One())},
	})

	s.testFetch(r, &FetchOptions{
		Tags: AllTags,
		RefSpecs: []config.RefSpec{
			// qualified branch to unqualified branch
			"+refs/heads/master:foo",
			// unqualified branch to unqualified branch
			"master:bar",
			// unqualified tag to unqualified branch
			config.RefSpec("+tree-tag:tree-tag"),
			// unqualified tag to qualified tag
			config.RefSpec("commit-tag:refs/tags/renamed-tag"),
		},
	}, []*plumbing.Reference{
		plumbing.NewReferenceFromStrings("refs/heads/foo", "f7b877701fbf855b44c0a9e86f3fdce2c298b07f"),
		plumbing.NewReferenceFromStrings("refs/heads/bar", "f7b877701fbf855b44c0a9e86f3fdce2c298b07f"),
		plumbing.NewReferenceFromStrings("refs/heads/tree-tag", "152175bf7e5580299fa1f0ba41ef6474cc043b70"),
		plumbing.NewReferenceFromStrings("refs/tags/tree-tag", "152175bf7e5580299fa1f0ba41ef6474cc043b70"),
		plumbing.NewReferenceFromStrings("refs/tags/renamed-tag", "ad7897c0fb8e7d9a9ba41fa66072cf06095a6cfc"),
		plumbing.NewReferenceFromStrings("refs/tags/commit-tag", "ad7897c0fb8e7d9a9ba41fa66072cf06095a6cfc"),
		plumbing.NewReferenceFromStrings("refs/tags/annotated-tag", "b742a2a9fa0afcfa9a6fad080980fbc26b007c69"),
		plumbing.NewReferenceFromStrings("refs/tags/blob-tag", "fe6cb94756faa81e5ed9240f9191b833db5f40ae"),
		plumbing.NewReferenceFromStrings("refs/tags/lightweight-tag", "f7b877701fbf855b44c0a9e86f3fdce2c298b07f"),
	})
}

func (s *RemoteSuite) TestFetchNonExistentReference() {
	r := NewRemote(memory.NewStorage(), &config.RemoteConfig{
		URLs: []string{s.GetLocalRepositoryURL(fixtures.ByTag("tags").One())},
	})

	err := r.Fetch(&FetchOptions{
		RefSpecs: []config.RefSpec{
			config.RefSpec("+refs/heads/foo:refs/remotes/origin/foo"),
		},
	})

	s.ErrorIs(err, ErrRemoteRefNotFound)
}

func (s *RemoteSuite) TestFetchContext() {
	r := NewRemote(memory.NewStorage(), &config.RemoteConfig{
		URLs: []string{s.GetLocalRepositoryURL(fixtures.ByTag("tags").One())},
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	err := r.FetchContext(ctx, &FetchOptions{
		RefSpecs: []config.RefSpec{
			config.RefSpec("+refs/heads/master:refs/remotes/origin/master"),
		},
	})
	s.NoError(err)
}

func (s *RemoteSuite) TestFetchContextCanceled() {
	r := NewRemote(memory.NewStorage(), &config.RemoteConfig{
		URLs: []string{s.GetLocalRepositoryURL(fixtures.ByTag("tags").One())},
	})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := r.FetchContext(ctx, &FetchOptions{
		RefSpecs: []config.RefSpec{
			config.RefSpec("+refs/heads/master:refs/remotes/origin/master"),
		},
	})
	s.ErrorIs(err, context.Canceled)
}

func (s *RemoteSuite) TestFetchWithAllTags() {
	r := NewRemote(memory.NewStorage(), &config.RemoteConfig{
		URLs: []string{s.GetLocalRepositoryURL(fixtures.ByTag("tags").One())},
	})

	s.testFetch(r, &FetchOptions{
		Tags: AllTags,
		RefSpecs: []config.RefSpec{
			config.RefSpec("+refs/heads/master:refs/remotes/origin/master"),
		},
	}, []*plumbing.Reference{
		plumbing.NewReferenceFromStrings("refs/remotes/origin/master", "f7b877701fbf855b44c0a9e86f3fdce2c298b07f"),
		plumbing.NewReferenceFromStrings("refs/tags/annotated-tag", "b742a2a9fa0afcfa9a6fad080980fbc26b007c69"),
		plumbing.NewReferenceFromStrings("refs/tags/tree-tag", "152175bf7e5580299fa1f0ba41ef6474cc043b70"),
		plumbing.NewReferenceFromStrings("refs/tags/commit-tag", "ad7897c0fb8e7d9a9ba41fa66072cf06095a6cfc"),
		plumbing.NewReferenceFromStrings("refs/tags/blob-tag", "fe6cb94756faa81e5ed9240f9191b833db5f40ae"),
		plumbing.NewReferenceFromStrings("refs/tags/lightweight-tag", "f7b877701fbf855b44c0a9e86f3fdce2c298b07f"),
	})
}

func (s *RemoteSuite) TestFetchDoesNotClobberExistingTag() {
	sto := memory.NewStorage()

	// A tag the user has already pinned to a specific object.
	pinned := plumbing.NewReferenceFromStrings("refs/tags/v1.0.0", "918c48b83bd081e863dbe1b80f8998f058cd8294")
	s.Require().NoError(sto.SetReference(pinned))

	r := NewRemote(sto, &config.RemoteConfig{
		URLs: []string{s.GetBasicLocalRepositoryURL()},
	})

	// The remote advertises refs/tags/v1.0.0 at a different object. A default
	// fetch auto-follows tags, but must not move a tag that already exists.
	err := r.Fetch(&FetchOptions{
		RefSpecs: []config.RefSpec{
			config.RefSpec("+refs/heads/*:refs/remotes/origin/*"),
		},
	})
	s.NoError(err)

	got, err := sto.Reference("refs/tags/v1.0.0")
	s.Require().NoError(err)
	s.Equal(pinned.Hash(), got.Hash())
}

func (s *RemoteSuite) TestFetchTagRefSpecDoesNotClobberExistingTag() {
	sto := memory.NewStorage()

	pinned := plumbing.NewReferenceFromStrings("refs/tags/v1.0.0", "918c48b83bd081e863dbe1b80f8998f058cd8294")
	s.Require().NoError(sto.SetReference(pinned))

	r := NewRemote(sto, &config.RemoteConfig{
		URLs: []string{s.GetBasicLocalRepositoryURL()},
	})

	err := r.Fetch(&FetchOptions{
		RefSpecs: []config.RefSpec{
			config.RefSpec("refs/tags/*:refs/tags/*"),
		},
	})
	s.ErrorIs(err, ErrForceNeeded)

	got, err := sto.Reference("refs/tags/v1.0.0")
	s.Require().NoError(err)
	s.Equal(pinned.Hash(), got.Hash())
}

func (s *RemoteSuite) TestFetchTagRefSpecWithNoTagsDoesNotClobberExistingTag() {
	sto := memory.NewStorage()

	pinned := plumbing.NewReferenceFromStrings("refs/tags/v1.0.0", "918c48b83bd081e863dbe1b80f8998f058cd8294")
	s.Require().NoError(sto.SetReference(pinned))

	r := NewRemote(sto, &config.RemoteConfig{
		URLs: []string{s.GetBasicLocalRepositoryURL()},
	})

	// NoTags only turns off tag following; the explicit tag refspec is
	// still refused, as git fetch --no-tags refuses it.
	err := r.Fetch(&FetchOptions{
		Tags: NoTags,
		RefSpecs: []config.RefSpec{
			config.RefSpec("refs/tags/*:refs/tags/*"),
		},
	})
	s.ErrorIs(err, ErrForceNeeded)

	got, err := sto.Reference("refs/tags/v1.0.0")
	s.Require().NoError(err)
	s.Equal(pinned.Hash(), got.Hash())
}

func (s *RemoteSuite) TestFetchForcedTagRefSpecClobbersExistingTag() {
	sto := memory.NewStorage()

	pinned := plumbing.NewReferenceFromStrings("refs/tags/v1.0.0", "918c48b83bd081e863dbe1b80f8998f058cd8294")
	s.Require().NoError(sto.SetReference(pinned))

	r := NewRemote(sto, &config.RemoteConfig{
		URLs: []string{s.GetBasicLocalRepositoryURL()},
	})

	// A forced tag refspec is the user asking for the update, so it must still
	// move an existing tag.
	err := r.Fetch(&FetchOptions{
		RefSpecs: []config.RefSpec{
			config.RefSpec("+refs/tags/*:refs/tags/*"),
		},
	})
	s.NoError(err)

	got, err := sto.Reference("refs/tags/v1.0.0")
	s.Require().NoError(err)
	s.Equal(plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5"), got.Hash())
}

func (s *RemoteSuite) TestFetchAllTagsDoesNotClobberExistingTag() {
	sto := memory.NewStorage()

	pinned := plumbing.NewReferenceFromStrings("refs/tags/v1.0.0", "918c48b83bd081e863dbe1b80f8998f058cd8294")
	s.Require().NoError(sto.SetReference(pinned))

	r := NewRemote(sto, &config.RemoteConfig{
		URLs: []string{s.GetBasicLocalRepositoryURL()},
	})

	err := r.Fetch(&FetchOptions{
		Tags: AllTags,
		RefSpecs: []config.RefSpec{
			config.RefSpec("+refs/heads/*:refs/remotes/origin/*"),
		},
	})
	s.ErrorIs(err, ErrForceNeeded)

	got, err := sto.Reference("refs/tags/v1.0.0")
	s.Require().NoError(err)
	s.Equal(pinned.Hash(), got.Hash())
}

func (s *RemoteSuite) TestFetchForcedAllTagsClobbersExistingTag() {
	sto := memory.NewStorage()

	pinned := plumbing.NewReferenceFromStrings("refs/tags/v1.0.0", "918c48b83bd081e863dbe1b80f8998f058cd8294")
	s.Require().NoError(sto.SetReference(pinned))

	r := NewRemote(sto, &config.RemoteConfig{
		URLs: []string{s.GetBasicLocalRepositoryURL()},
	})

	err := r.Fetch(&FetchOptions{
		Force: true,
		Tags:  AllTags,
		RefSpecs: []config.RefSpec{
			config.RefSpec("+refs/heads/*:refs/remotes/origin/*"),
		},
	})
	s.NoError(err)

	got, err := sto.Reference("refs/tags/v1.0.0")
	s.Require().NoError(err)
	s.Equal(plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5"), got.Hash())
}

func (s *RemoteSuite) TestFetchWithNoTags() {
	r := NewRemote(memory.NewStorage(), &config.RemoteConfig{
		URLs: []string{s.GetLocalRepositoryURL(fixtures.ByTag("tags").One())},
	})

	s.testFetch(r, &FetchOptions{
		Tags: NoTags,
		RefSpecs: []config.RefSpec{
			config.RefSpec("+refs/heads/*:refs/remotes/origin/*"),
		},
	}, []*plumbing.Reference{
		plumbing.NewReferenceFromStrings("refs/remotes/origin/master", "f7b877701fbf855b44c0a9e86f3fdce2c298b07f"),
	})
}

func (s *RemoteSuite) TestFetchWithDepth() {
	s.T().Skip("We don't support packing shallow-file in go-git server-side" +
		"yet. Since we're using local repositories here, the test will use the" +
		"server-side implementation. See transport/upload_pack.go and" +
		"packfile/encoder.go")
	r := NewRemote(memory.NewStorage(), &config.RemoteConfig{
		URLs: []string{s.GetBasicLocalRepositoryURL()},
	})

	s.testFetch(r, &FetchOptions{
		Depth: 1,
		RefSpecs: []config.RefSpec{
			config.RefSpec("+refs/heads/*:refs/remotes/origin/*"),
		},
	}, []*plumbing.Reference{
		plumbing.NewReferenceFromStrings("refs/remotes/origin/master", "6ecf0ef2c2dffb796033e5a02219af86ec6584e5"),
		plumbing.NewReferenceFromStrings("refs/remotes/origin/branch", "e8d3ffab552895c19b9fcf7aa264d277cde33881"),
		plumbing.NewReferenceFromStrings("refs/tags/v1.0.0", "6ecf0ef2c2dffb796033e5a02219af86ec6584e5"),
	})

	s.Len(r.s.(*memory.Storage).Objects, 18)
}

func (s *RemoteSuite) TestFetchWithDepthChange() {
	s.T().Skip("We don't support packing shallow-file in go-git server-side" +
		"yet. Since we're using local repositories here, the test will use the" +
		"server-side implementation. See transport/upload_pack.go and" +
		"packfile/encoder.go")
	r := NewRemote(memory.NewStorage(), &config.RemoteConfig{
		URLs: []string{s.GetBasicLocalRepositoryURL()},
	})

	s.testFetch(r, &FetchOptions{
		Depth: 1,
		RefSpecs: []config.RefSpec{
			config.RefSpec("refs/heads/master:refs/heads/master"),
		},
	}, []*plumbing.Reference{
		plumbing.NewReferenceFromStrings("refs/heads/master", "6ecf0ef2c2dffb796033e5a02219af86ec6584e5"),
	})
	s.Len(r.s.(*memory.Storage).Commits, 1)

	s.testFetch(r, &FetchOptions{
		Depth: 3,
		RefSpecs: []config.RefSpec{
			config.RefSpec("refs/heads/master:refs/heads/master"),
		},
	}, []*plumbing.Reference{
		plumbing.NewReferenceFromStrings("refs/heads/master", "6ecf0ef2c2dffb796033e5a02219af86ec6584e5"),
	})
	s.Len(r.s.(*memory.Storage).Commits, 3)
}

func (s *RemoteSuite) testFetch(r *Remote, o *FetchOptions, expected []*plumbing.Reference) {
	s.T().Helper()
	err := r.Fetch(o)
	s.NoError(err)

	var refs int
	l, err := r.s.IterReferences()
	s.Require().NoError(err)
	err = l.ForEach(func(*plumbing.Reference) error { refs++; return nil })
	s.Require().NoError(err)

	s.Len(expected, refs)

	for _, exp := range expected {
		r, err := r.s.Reference(exp.Name())
		s.Require().NoError(err)
		s.Equal(exp.String(), r.String())
	}
}

func (s *RemoteSuite) TestFetchOfMissingObjects() {
	dotgit, err := fixtures.Basic().One().DotGit()
	s.Require().NoError(err)
	s.Require().NoError(util.RemoveAll(dotgit, "objects/pack"))

	storage := filesystem.NewStorage(dotgit, cache.NewObjectLRUDefault())

	r, err := Open(storage, nil)
	s.Require().NoError(err)
	defer func() { _ = r.Close() }()

	// Confirm we are missing a commit
	_, err = r.CommitObject(plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5"))
	s.Require().ErrorIs(err, plumbing.ErrObjectNotFound)

	// Refetch to get all the missing objects
	err = r.Fetch(&FetchOptions{})
	s.NoError(err)

	// Confirm we now have the commit
	_, err = r.CommitObject(plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5"))
	s.NoError(err)
}

func (s *RemoteSuite) TestFetchWithProgress() {
	// TODO: This test fails because we don't currently support streaming
	// progress messages server-side (i.e. we don't send the progress messages
	// to the client). We support the other direction reading progress messages
	// from the server.
	s.T().Skip("we don't currently support streaming progress messages server-side")
	url := s.GetBasicLocalRepositoryURL()
	sto := memory.NewStorage()
	buf := bytes.NewBuffer(nil)

	r := NewRemote(sto, &config.RemoteConfig{Name: "foo", URLs: []string{url}})

	refspec := config.RefSpec("+refs/heads/*:refs/remotes/origin/*")
	err := r.Fetch(&FetchOptions{
		RefSpecs: []config.RefSpec{refspec},
		Progress: buf,
	})

	s.NoError(err)
	s.Len(sto.Objects, 31)

	s.NotEqual(0, buf.Len())
}

type mockPackfileWriter struct {
	storage.Storer
	PackfileWriterCalled bool
}

func (m *mockPackfileWriter) PackfileWriter() (io.WriteCloser, error) {
	m.PackfileWriterCalled = true
	return m.Storer.(storer.PackfileWriter).PackfileWriter()
}

func (s *RemoteSuite) TestFetchWithPackfileWriter() {
	fs := s.TemporalFilesystem()

	fss := filesystem.NewStorage(fs, cache.NewObjectLRUDefault())
	defer func() { _ = fss.Close() }()
	mock := &mockPackfileWriter{Storer: fss}

	url := s.GetBasicLocalRepositoryURL()
	r := NewRemote(mock, &config.RemoteConfig{Name: "foo", URLs: []string{url}})

	refspec := config.RefSpec("+refs/heads/*:refs/remotes/origin/*")
	err := r.Fetch(&FetchOptions{
		RefSpecs: []config.RefSpec{refspec},
	})

	s.NoError(err)

	var count int
	iter, err := mock.IterEncodedObjects(plumbing.AnyObject)
	s.NoError(err)

	iter.ForEach(func(plumbing.EncodedObject) error {
		count++
		return nil
	})

	s.Equal(31, count)
	s.True(mock.PackfileWriterCalled)
}

func (s *RemoteSuite) TestFetchNoErrAlreadyUpToDate() {
	url := s.GetBasicLocalRepositoryURL()
	s.doTestFetchNoErrAlreadyUpToDate(url)
}

func (s *RemoteSuite) TestFetchNoErrAlreadyUpToDateButStillUpdateLocalRemoteRefs() {
	r := NewRemote(memory.NewStorage(), &config.RemoteConfig{
		URLs: []string{s.GetBasicLocalRepositoryURL()},
	})

	o := &FetchOptions{
		RefSpecs: []config.RefSpec{
			config.RefSpec("+refs/heads/*:refs/remotes/origin/*"),
		},
	}

	err := r.Fetch(o)
	s.NoError(err)

	// Simulate an out of date remote ref even though we have the new commit locally
	r.s.SetReference(plumbing.NewReferenceFromStrings(
		"refs/remotes/origin/master", "918c48b83bd081e863dbe1b80f8998f058cd8294",
	))

	err = r.Fetch(o)
	s.NoError(err)

	exp := plumbing.NewReferenceFromStrings(
		"refs/remotes/origin/master", "6ecf0ef2c2dffb796033e5a02219af86ec6584e5",
	)

	ref, err := r.s.Reference("refs/remotes/origin/master")
	s.NoError(err)
	s.Equal(ref.String(), exp.String())
}

func (s *RemoteSuite) TestFetchNoErrAlreadyUpToDateWithNonCommitObjects() {
	fixture := fixtures.ByTag("tags").One()
	url := s.GetLocalRepositoryURL(fixture)
	s.doTestFetchNoErrAlreadyUpToDate(url)
}

func (s *RemoteSuite) doTestFetchNoErrAlreadyUpToDate(url string) {
	r := NewRemote(memory.NewStorage(), &config.RemoteConfig{URLs: []string{url}})

	o := &FetchOptions{
		RefSpecs: []config.RefSpec{
			config.RefSpec("+refs/heads/*:refs/remotes/origin/*"),
		},
	}

	err := r.Fetch(o)
	s.NoError(err)
	err = r.Fetch(o)
	s.ErrorIs(err, NoErrAlreadyUpToDate)
}

func (s *RemoteSuite) testFetchFastForward(sto storage.Storer) {
	r := NewRemote(sto, &config.RemoteConfig{
		URLs: []string{s.GetBasicLocalRepositoryURL()},
	})

	s.testFetch(r, &FetchOptions{
		RefSpecs: []config.RefSpec{
			config.RefSpec("+refs/heads/master:refs/heads/master"),
		},
	}, []*plumbing.Reference{
		plumbing.NewReferenceFromStrings("refs/heads/master", "6ecf0ef2c2dffb796033e5a02219af86ec6584e5"),
	})

	// First make sure that we error correctly when a force is required.
	err := r.Fetch(&FetchOptions{
		RefSpecs: []config.RefSpec{
			config.RefSpec("refs/heads/branch:refs/heads/master"),
		},
	})
	s.ErrorIs(err, ErrForceNeeded)

	// And that forcing it fixes the problem.
	err = r.Fetch(&FetchOptions{
		RefSpecs: []config.RefSpec{
			config.RefSpec("+refs/heads/branch:refs/heads/master"),
		},
	})
	s.NoError(err)

	// Now test that a fast-forward, non-force fetch works.
	r.s.SetReference(plumbing.NewReferenceFromStrings(
		"refs/heads/master", "918c48b83bd081e863dbe1b80f8998f058cd8294",
	))
	s.testFetch(r, &FetchOptions{
		RefSpecs: []config.RefSpec{
			config.RefSpec("refs/heads/master:refs/heads/master"),
		},
	}, []*plumbing.Reference{
		plumbing.NewReferenceFromStrings("refs/heads/master", "6ecf0ef2c2dffb796033e5a02219af86ec6584e5"),
	})
}

func (s *RemoteSuite) TestFetchFastForwardMem() {
	s.testFetchFastForward(memory.NewStorage())
}

func (s *RemoteSuite) TestFetchFastForwardFS() {
	fs := s.TemporalFilesystem()

	fss := filesystem.NewStorage(fs, cache.NewObjectLRUDefault())
	defer func() { _ = fss.Close() }()

	// This exercises `storage.filesystem.Storage.CheckAndSetReference()`.
	s.testFetchFastForward(fss)
}

func (s *RemoteSuite) TestString() {
	r := NewRemote(nil, &config.RemoteConfig{
		Name: "foo",
		URLs: []string{"https://github.com/git-fixtures/basic.git"},
	})

	s.Equal(""+
		"foo\thttps://github.com/git-fixtures/basic.git (fetch)\n"+
		"foo\thttps://github.com/git-fixtures/basic.git (push)",
		r.String(),
	)
}

func (s *RemoteSuite) TestPushToEmptyRepository() {
	url := s.T().TempDir()
	server, err := PlainInit(url, true)
	s.NoError(err)
	defer func() { _ = server.Close() }()

	srcFs, err := fixtures.Basic().One().DotGit()
	s.Require().NoError(err)
	sto := filesystem.NewStorage(srcFs, cache.NewObjectLRUDefault())
	defer func() { _ = sto.Close() }()

	r := NewRemote(sto, &config.RemoteConfig{
		Name: DefaultRemoteName,
		URLs: []string{url},
	})

	rs := config.RefSpec("refs/heads/*:refs/heads/*")
	err = r.Push(&PushOptions{
		RefSpecs: []config.RefSpec{rs},
	})
	s.NoError(err)

	iter, err := r.s.IterReferences()
	s.NoError(err)

	expected := make(map[string]string)
	iter.ForEach(func(ref *plumbing.Reference) error {
		if !ref.Name().IsBranch() {
			return nil
		}

		expected[ref.Name().String()] = ref.Hash().String()
		return nil
	})
	s.NoError(err)

	AssertReferences(s.T(), server, expected)
}

func (s *RemoteSuite) TestPushContext() {
	url := s.T().TempDir()
	server, err := PlainInit(url, true)
	s.NoError(err)
	defer func() { _ = server.Close() }()

	fs, err := fixtures.ByURL("https://github.com/git-fixtures/tags.git").One().DotGit()
	s.Require().NoError(err)
	sto := filesystem.NewStorage(fs, cache.NewObjectLRUDefault())
	defer func() { _ = sto.Close() }()

	r := NewRemote(sto, &config.RemoteConfig{
		Name: DefaultRemoteName,
		URLs: []string{url},
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	numGoroutines := runtime.NumGoroutine()

	err = r.PushContext(ctx, &PushOptions{
		RefSpecs: []config.RefSpec{"refs/tags/*:refs/tags/*"},
	})
	s.NoError(err)

	eventually(s, func() bool {
		return runtime.NumGoroutine() <= numGoroutines
	})
}

func (s *RemoteSuite) TestPushPushOptions() {
	url := s.T().TempDir()
	server, err := PlainInit(url, true)
	s.Require().NoError(err)
	defer func() { _ = server.Close() }()

	fs, err := fixtures.Basic().One().DotGit()
	s.Require().NoError(err)
	sto := filesystem.NewStorage(fs, cache.NewObjectLRUDefault())
	defer func() { _ = sto.Close() }()

	r := NewRemote(sto, &config.RemoteConfig{
		Name: DefaultRemoteName,
		URLs: []string{url},
	})

	// TODO: Validate the push options was received by the server and implement
	// server-side hooks.
	err = r.Push(&PushOptions{
		Options: []string{
			"iam-a-push-option",
		},
	})
	s.Require().NoError(err)
}

func eventually(s *RemoteSuite, condition func() bool) {
	select {
	case <-time.After(5 * time.Second):
		s.Fail("failed to meet eventual condition")
	default:
		if v := condition(); v {
			s.True(v)
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (s *RemoteSuite) TestPushContextCanceled() {
	url := s.T().TempDir()
	server, err := PlainInit(url, true)
	s.NoError(err)
	defer func() { _ = server.Close() }()

	fs, err := fixtures.ByURL("https://github.com/git-fixtures/tags.git").One().DotGit()
	s.Require().NoError(err)
	sto := filesystem.NewStorage(fs, cache.NewObjectLRUDefault())
	defer func() { _ = sto.Close() }()

	r := NewRemote(sto, &config.RemoteConfig{
		Name: DefaultRemoteName,
		URLs: []string{url},
	})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	numGoroutines := runtime.NumGoroutine()

	err = r.PushContext(ctx, &PushOptions{
		RefSpecs: []config.RefSpec{"refs/tags/*:refs/tags/*"},
	})
	s.ErrorIs(err, context.Canceled)

	eventually(s, func() bool {
		return runtime.NumGoroutine() <= numGoroutines
	})
}

func (s *RemoteSuite) TestPushTags() {
	url := s.T().TempDir()
	server, err := PlainInit(url, true)
	s.NoError(err)
	defer func() { _ = server.Close() }()

	fs, err := fixtures.ByURL("https://github.com/git-fixtures/tags.git").One().DotGit()
	s.Require().NoError(err)
	sto := filesystem.NewStorage(fs, cache.NewObjectLRUDefault())
	defer func() { _ = sto.Close() }()

	r := NewRemote(sto, &config.RemoteConfig{
		Name: DefaultRemoteName,
		URLs: []string{url},
	})

	err = r.Push(&PushOptions{
		RefSpecs: []config.RefSpec{"refs/tags/*:refs/tags/*"},
	})
	s.NoError(err)

	AssertReferences(s.T(), server, map[string]string{
		"refs/tags/lightweight-tag": "f7b877701fbf855b44c0a9e86f3fdce2c298b07f",
		"refs/tags/annotated-tag":   "b742a2a9fa0afcfa9a6fad080980fbc26b007c69",
		"refs/tags/commit-tag":      "ad7897c0fb8e7d9a9ba41fa66072cf06095a6cfc",
		"refs/tags/blob-tag":        "fe6cb94756faa81e5ed9240f9191b833db5f40ae",
		"refs/tags/tree-tag":        "152175bf7e5580299fa1f0ba41ef6474cc043b70",
	})
}

func TestCheckTagUpdateZeroOldID(t *testing.T) {
	t.Parallel()

	for _, f := range []formatcfg.ObjectFormat{formatcfg.SHA1, formatcfg.SHA256} {
		cmd := &packp.Command{
			Name: plumbing.NewTagReferenceName("v1.0.0"),
			Old:  plumbing.ZeroID(f),
			New:  plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5"),
		}
		require.NoError(t, checkTagUpdate(cmd), f.String())
	}
}

func (s *RemoteSuite) TestPushTagsByOID() {
	url := s.T().TempDir()

	server, err := PlainInit(url, true)
	s.NoError(err)
	defer func() { _ = server.Close() }()

	fs, err := fixtures.ByURL("https://github.com/git-fixtures/tags.git").One().DotGit()
	s.Require().NoError(err)
	sto := filesystem.NewStorage(fs, cache.NewObjectLRUDefault())
	defer func() { _ = sto.Close() }()

	r := NewRemote(sto, &config.RemoteConfig{
		Name: DefaultRemoteName,
		URLs: []string{url},
	})

	err = r.Push(&PushOptions{
		RefSpecs: []config.RefSpec{
			"f7b877701fbf855b44c0a9e86f3fdce2c298b07f:refs/tags/lightweight-tag-copy",
			"b742a2a9fa0afcfa9a6fad080980fbc26b007c69:refs/tags/annotated-tag-copy",
			"ad7897c0fb8e7d9a9ba41fa66072cf06095a6cfc:refs/tags/commit-tag-copy",
			"fe6cb94756faa81e5ed9240f9191b833db5f40ae:refs/tags/blob-tag-copy",
			"152175bf7e5580299fa1f0ba41ef6474cc043b70:refs/tags/tree-tag-copy",
		},
		FollowTags: false,
	})
	s.NoError(err)

	AssertReferences(s.T(), server, map[string]string{
		"refs/tags/lightweight-tag-copy": "f7b877701fbf855b44c0a9e86f3fdce2c298b07f",
		"refs/tags/annotated-tag-copy":   "b742a2a9fa0afcfa9a6fad080980fbc26b007c69",
		"refs/tags/commit-tag-copy":      "ad7897c0fb8e7d9a9ba41fa66072cf06095a6cfc",
		"refs/tags/blob-tag-copy":        "fe6cb94756faa81e5ed9240f9191b833db5f40ae",
		"refs/tags/tree-tag-copy":        "152175bf7e5580299fa1f0ba41ef6474cc043b70",
	})
}

func (s *RemoteSuite) testPushByOID(oid, refName string) {
	url := s.T().TempDir()

	server, err := PlainInit(url, true)
	s.NoError(err)
	defer func() { _ = server.Close() }()

	fs, err := fixtures.ByURL("https://github.com/git-fixtures/tags.git").One().DotGit()
	s.Require().NoError(err)
	sto := filesystem.NewStorage(fs, cache.NewObjectLRUDefault())
	defer func() { _ = sto.Close() }()

	r := NewRemote(sto, &config.RemoteConfig{
		Name: DefaultRemoteName,
		URLs: []string{url},
	})

	err = r.Push(&PushOptions{
		RefSpecs: []config.RefSpec{
			config.RefSpec(oid + ":" + refName),
		},
		FollowTags: false,
	})
	s.NoError(err)

	AssertReferences(s.T(), server, map[string]string{
		refName: oid,
	})
}

func (s *RemoteSuite) TestPushBlobByOID() {
	s.testPushByOID("e69de29bb2d1d6434b8b29ae775ad8c2e48c5391", "refs/misc/myblob")
}

func (s *RemoteSuite) TestPushTreeByOID() {
	s.testPushByOID("70846e9a10ef7b41064b40f07713d5b8b9a8fc73", "refs/misc/mytree")
}

func (s *RemoteSuite) TestPushFollowTags() {
	url := s.T().TempDir()
	server, err := PlainInit(url, true)
	s.NoError(err)
	defer func() { _ = server.Close() }()

	fs, err := fixtures.ByURL("https://github.com/git-fixtures/basic.git").One().DotGit()
	s.Require().NoError(err)
	sto := filesystem.NewStorage(fs, cache.NewObjectLRUDefault())

	r := NewRemote(sto, &config.RemoteConfig{
		Name: DefaultRemoteName,
		URLs: []string{url},
	})

	localRepo := newRepository(sto, fs)
	defer func() { _ = localRepo.Close() }()
	tipTag, err := localRepo.CreateTag(
		"tip",
		plumbing.NewHash("e8d3ffab552895c19b9fcf7aa264d277cde33881"),
		&CreateTagOptions{
			Message: "an annotated tag",
		},
	)
	s.NoError(err)

	initialTag, err := localRepo.CreateTag(
		"initial-commit",
		plumbing.NewHash("b029517f6300c2da0f4b651b8642506cd6aaf45d"),
		&CreateTagOptions{
			Message: "a tag for the initial commit",
		},
	)
	s.NoError(err)

	_, err = localRepo.CreateTag(
		"master-tag",
		plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5"),
		&CreateTagOptions{
			Message: "a tag with a commit not reachable from branch",
		},
	)
	s.NoError(err)

	err = r.Push(&PushOptions{
		RefSpecs:   []config.RefSpec{"+refs/heads/branch:refs/heads/branch"},
		FollowTags: true,
	})
	s.NoError(err)

	AssertReferences(s.T(), server, map[string]string{
		"refs/heads/branch":        "e8d3ffab552895c19b9fcf7aa264d277cde33881",
		"refs/tags/tip":            tipTag.Hash().String(),
		"refs/tags/initial-commit": initialTag.Hash().String(),
	})

	AssertReferencesMissing(s.T(), server, []string{
		"refs/tags/master-tag",
	})
}

func (s *RemoteSuite) TestPushNoErrAlreadyUpToDate() {
	fs, err := fixtures.Basic().One().DotGit(fixtures.WithTargetDir(s.T().TempDir))
	s.Require().NoError(err)
	sto := filesystem.NewStorage(fs, cache.NewObjectLRUDefault())
	defer func() { _ = sto.Close() }()

	r := NewRemote(sto, &config.RemoteConfig{
		Name: DefaultRemoteName,
		URLs: []string{fs.Root()},
	})

	err = r.Push(&PushOptions{
		RefSpecs: []config.RefSpec{"refs/heads/*:refs/heads/*"},
	})
	s.ErrorIs(err, NoErrAlreadyUpToDate)
}

func (s *RemoteSuite) TestPushSourceRefSpecMatchingNothing() {
	populatedServer, err := PlainClone(s.T().TempDir(), &CloneOptions{URL: s.GetBasicLocalRepositoryURL()})
	s.Require().NoError(err)
	defer func() { _ = populatedServer.Close() }()

	emptyServer, err := PlainInit(s.T().TempDir(), true)
	s.Require().NoError(err)
	defer func() { _ = emptyServer.Close() }()

	servers := map[string]*Repository{
		"populated remote": populatedServer,
		"empty remote":     emptyServer,
	}

	tests := []struct {
		name     string
		refSpecs []config.RefSpec
		prune    bool
		wantErr  error
	}{
		{
			name:     "explicit source naming no ref or object",
			refSpecs: []config.RefSpec{"refs/heads/nosuch:refs/heads/nosuch"},
			wantErr:  ErrUnmatchedRefSpec,
		},
		{
			name:     "forced explicit source naming no ref or object",
			refSpecs: []config.RefSpec{"+refs/heads/nosuch:refs/heads/nosuch"},
			wantErr:  ErrUnmatchedRefSpec,
		},
		{
			name:     "explicit source naming no ref with prune",
			refSpecs: []config.RefSpec{"refs/heads/nosuch:refs/heads/nosuch"},
			prune:    true,
			wantErr:  ErrUnmatchedRefSpec,
		},
		{
			name: "unmatched explicit source after a matching one",
			refSpecs: []config.RefSpec{
				"refs/heads/master:refs/heads/copy",
				"refs/heads/nosuch:refs/heads/nosuch",
			},
			wantErr: ErrUnmatchedRefSpec,
		},
		{
			name: "unmatched explicit source before a delete",
			refSpecs: []config.RefSpec{
				"refs/heads/nosuch:refs/heads/nosuch",
				":refs/heads/gone",
			},
			wantErr: ErrUnmatchedRefSpec,
		},
		{
			name:     "wildcard source matching no ref",
			refSpecs: []config.RefSpec{"refs/nosuch/*:refs/nosuch/*"},
			wantErr:  NoErrAlreadyUpToDate,
		},
	}

	for serverName, server := range servers {
		for _, tt := range tests {
			s.Run(serverName+"/"+tt.name, func() {
				local, err := PlainClone(s.T().TempDir(), &CloneOptions{
					URL:  s.GetBasicLocalRepositoryURL(),
					Bare: true,
				})
				s.Require().NoError(err)
				defer func() { _ = local.Close() }()

				remote := NewRemote(local.Storer, &config.RemoteConfig{
					Name: DefaultRemoteName,
					URLs: []string{server.Storer.(*filesystem.Storage).Filesystem().Root()},
				})

				err = remote.Push(&PushOptions{RefSpecs: tt.refSpecs, Prune: tt.prune})
				s.ErrorIs(err, tt.wantErr)

				_, err = server.Reference("refs/heads/copy", true)
				s.ErrorIs(err, plumbing.ErrReferenceNotFound)
			})
		}
	}
}

func (s *RemoteSuite) TestPushUnmatchedRefSpecNamesSource() {
	local, err := PlainClone(s.T().TempDir(), &CloneOptions{
		URL:  s.GetBasicLocalRepositoryURL(),
		Bare: true,
	})
	s.Require().NoError(err)
	defer func() { _ = local.Close() }()

	server, err := PlainInit(s.T().TempDir(), true)
	s.Require().NoError(err)
	defer func() { _ = server.Close() }()

	remote := NewRemote(local.Storer, &config.RemoteConfig{
		Name: DefaultRemoteName,
		URLs: []string{server.Storer.(*filesystem.Storage).Filesystem().Root()},
	})

	err = remote.Push(&PushOptions{RefSpecs: []config.RefSpec{"refs/heads/nosuch:refs/heads/x"}})
	s.ErrorContains(err, `"refs/heads/nosuch"`)
}

func (s *RemoteSuite) TestPushExplicitSourceRefSpecCases() {
	local, err := PlainClone(s.T().TempDir(), &CloneOptions{
		URL:  s.GetBasicLocalRepositoryURL(),
		Bare: true,
	})
	s.Require().NoError(err)
	defer func() { _ = local.Close() }()

	head, err := local.Reference("refs/heads/master", true)
	s.Require().NoError(err)

	tests := []struct {
		name    string
		refSpec config.RefSpec
	}{
		{name: "local branch", refSpec: "refs/heads/master:refs/heads/new"},
		{name: "object ID", refSpec: config.RefSpec(head.Hash().String() + ":refs/heads/new")},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			server, err := PlainInit(s.T().TempDir(), true)
			s.Require().NoError(err)
			defer func() { _ = server.Close() }()

			remote := NewRemote(local.Storer, &config.RemoteConfig{
				Name: DefaultRemoteName,
				URLs: []string{server.Storer.(*filesystem.Storage).Filesystem().Root()},
			})

			s.NoError(remote.Push(&PushOptions{RefSpecs: []config.RefSpec{tt.refSpec}}))
			AssertReferences(s.T(), server, map[string]string{"refs/heads/new": head.Hash().String()})
		})
	}
}

func (s *RemoteSuite) TestPushDeleteReference() {
	fs, err := fixtures.Basic().One().DotGit(fixtures.WithTargetDir(s.T().TempDir))
	s.Require().NoError(err)
	sto := filesystem.NewStorage(fs, cache.NewObjectLRUDefault())
	defer func() { _ = sto.Close() }()

	r, err := PlainClone(s.T().TempDir(), &CloneOptions{
		URL:  fs.Root(),
		Bare: true,
	})
	s.Require().NoError(err)
	defer func() { _ = r.Close() }()

	remote, err := r.Remote(DefaultRemoteName)
	s.NoError(err)

	err = remote.Push(&PushOptions{
		RefSpecs: []config.RefSpec{":refs/heads/branch"},
	})
	s.NoError(err)

	_, err = sto.Reference(plumbing.ReferenceName("refs/heads/branch"))
	s.ErrorIs(err, plumbing.ErrReferenceNotFound)

	_, err = r.Storer.Reference(plumbing.ReferenceName("refs/heads/branch"))
	s.ErrorIs(err, plumbing.ErrReferenceNotFound)
}

func (s *RemoteSuite) TestForcePushDeleteReference() {
	fs, err := fixtures.Basic().One().DotGit(fixtures.WithTargetDir(s.T().TempDir))
	s.Require().NoError(err)

	sto := filesystem.NewStorage(fs, cache.NewObjectLRUDefault())
	defer func() { _ = sto.Close() }()

	r, err := PlainClone(s.T().TempDir(), &CloneOptions{
		URL:  fs.Root(),
		Bare: true,
	})
	s.Require().NoError(err)
	defer func() { _ = r.Close() }()

	remote, err := r.Remote(DefaultRemoteName)
	s.NoError(err)

	err = remote.Push(&PushOptions{
		RefSpecs: []config.RefSpec{":refs/heads/branch"},
		Force:    true,
	})
	s.NoError(err)

	_, err = sto.Reference(plumbing.ReferenceName("refs/heads/branch"))
	s.ErrorIs(err, plumbing.ErrReferenceNotFound)

	_, err = r.Storer.Reference(plumbing.ReferenceName("refs/heads/branch"))
	s.ErrorIs(err, plumbing.ErrReferenceNotFound)
}

func (s *RemoteSuite) TestPushRejectNonFastForward() {
	fs, err := fixtures.Basic().One().DotGit(fixtures.WithTargetDir(s.T().TempDir))
	s.Require().NoError(err)

	server := filesystem.NewStorage(fs, cache.NewObjectLRUDefault())
	defer func() { _ = server.Close() }()

	r, err := PlainClone(s.T().TempDir(), &CloneOptions{URL: fs.Root(), Bare: true})
	s.Require().NoError(err)
	defer func() { _ = r.Close() }()

	remote, err := r.Remote(DefaultRemoteName)
	s.Require().NoError(err)

	branch := plumbing.ReferenceName("refs/heads/branch")
	oldRef, err := server.Reference(branch)
	s.NoError(err)
	s.NotNil(oldRef)

	err = remote.Push(&PushOptions{RefSpecs: []config.RefSpec{
		"refs/heads/master:refs/heads/branch",
	}})
	s.ErrorContains(err, "non-fast-forward update: refs/heads/branch")

	newRef, err := server.Reference(branch)
	s.NoError(err)
	s.Equal(oldRef, newRef)
}

func (s *RemoteSuite) TestPushRejectExistingTagUpdate() {
	server, local, remote, oldHash, newHash := s.newPushExistingTagUpdate()

	err := local.Storer.SetReference(plumbing.NewHashReference("refs/tags/v1", newHash))
	s.Require().NoError(err)

	err = remote.Push(&PushOptions{RefSpecs: []config.RefSpec{
		"refs/tags/v1:refs/tags/v1",
	}})
	s.ErrorContains(err, "tag already exists: refs/tags/v1")

	AssertReferences(s.T(), server, map[string]string{
		"refs/tags/v1": oldHash.String(),
	})
}

func (s *RemoteSuite) TestPushRejectExistingTagUpdateByOID() {
	server, _, remote, oldHash, newHash := s.newPushExistingTagUpdate()

	err := remote.Push(&PushOptions{RefSpecs: []config.RefSpec{
		config.RefSpec(newHash.String() + ":refs/tags/v1"),
	}})
	s.ErrorContains(err, "tag already exists: refs/tags/v1")

	AssertReferences(s.T(), server, map[string]string{
		"refs/tags/v1": oldHash.String(),
	})
}

func (s *RemoteSuite) TestPushRejectExistingTagUpdateToAnnotatedTag() {
	server, local, remote, oldHash, newHash := s.newPushExistingTagUpdate()

	_, err := local.CreateTag("v1-annotated", newHash, &CreateTagOptions{
		Tagger:  defaultSignature(),
		Message: "annotated tag",
	})
	s.Require().NoError(err)

	err = remote.Push(&PushOptions{RefSpecs: []config.RefSpec{
		"refs/tags/v1-annotated:refs/tags/v1",
	}})
	s.ErrorContains(err, "tag already exists: refs/tags/v1")

	AssertReferences(s.T(), server, map[string]string{
		"refs/tags/v1": oldHash.String(),
	})
}

func (s *RemoteSuite) TestPushForceUpdatesExistingTag() {
	server, local, remote, _, newHash := s.newPushExistingTagUpdate()

	err := local.Storer.SetReference(plumbing.NewHashReference("refs/tags/v1", newHash))
	s.Require().NoError(err)

	err = remote.Push(&PushOptions{RefSpecs: []config.RefSpec{
		"+refs/tags/v1:refs/tags/v1",
	}})
	s.NoError(err)

	AssertReferences(s.T(), server, map[string]string{
		"refs/tags/v1": newHash.String(),
	})
}

func (s *RemoteSuite) newPushExistingTagUpdate() (*Repository, *Repository, *Remote, plumbing.Hash, plumbing.Hash) {
	s.T().Helper()

	dir := s.T().TempDir()
	remoteURL := filepath.Join(dir, "remote")

	server, err := PlainInit(remoteURL, true)
	s.Require().NoError(err)
	s.T().Cleanup(func() { _ = server.Close() })

	local, err := PlainInit(filepath.Join(dir, "local"), false)
	s.Require().NoError(err)
	s.T().Cleanup(func() { _ = local.Close() })

	oldHash := CommitNewFile(s.T(), local, "old")
	newHash := CommitNewFile(s.T(), local, "new")

	_, err = local.CreateTag("v1", oldHash, nil)
	s.Require().NoError(err)

	remote, err := local.CreateRemote(&config.RemoteConfig{
		Name: DefaultRemoteName,
		URLs: []string{remoteURL},
	})
	s.Require().NoError(err)

	err = remote.Push(&PushOptions{RefSpecs: []config.RefSpec{
		"refs/tags/v1:refs/tags/v1",
	}})
	s.Require().NoError(err)

	return server, local, remote, oldHash, newHash
}

func (s *RemoteSuite) TestPushForce() {
	f := fixtures.Basic().One()
	dotgit, dotgitErr := f.DotGit()
	s.Require().NoError(dotgitErr)
	sto := filesystem.NewStorage(dotgit, cache.NewObjectLRUDefault())
	defer func() { _ = sto.Close() }()

	dstFs, dstErr := f.DotGit(fixtures.WithTargetDir(s.T().TempDir))
	s.Require().NoError(dstErr)
	dstSto := filesystem.NewStorage(dstFs, cache.NewObjectLRUDefault())
	defer func() { _ = dstSto.Close() }()

	r := NewRemote(sto, &config.RemoteConfig{
		Name: DefaultRemoteName,
		URLs: []string{dstFs.Root()},
	})

	oldRef, err := dstSto.Reference(plumbing.ReferenceName("refs/heads/branch"))
	s.NoError(err)
	s.NotNil(oldRef)

	err = r.Push(&PushOptions{RefSpecs: []config.RefSpec{
		config.RefSpec("+refs/heads/master:refs/heads/branch"),
	}})
	s.NoError(err)

	newRef, err := dstSto.Reference(plumbing.ReferenceName("refs/heads/branch"))
	s.NoError(err)
	s.NotEqual(oldRef, newRef)
}

func (s *RemoteSuite) TestPushForceWithOption() {
	f := fixtures.Basic().One()
	dotgit, dotgitErr := f.DotGit()
	s.Require().NoError(dotgitErr)
	sto := filesystem.NewStorage(dotgit, cache.NewObjectLRUDefault())
	defer func() { _ = sto.Close() }()

	dstFs, dstErr := f.DotGit(fixtures.WithTargetDir(s.T().TempDir))
	s.Require().NoError(dstErr)
	dstSto := filesystem.NewStorage(dstFs, cache.NewObjectLRUDefault())
	defer func() { _ = dstSto.Close() }()

	r := NewRemote(sto, &config.RemoteConfig{
		Name: DefaultRemoteName,
		URLs: []string{dstFs.Root()},
	})

	oldRef, err := dstSto.Reference(plumbing.ReferenceName("refs/heads/branch"))
	s.NoError(err)
	s.NotNil(oldRef)

	err = r.Push(&PushOptions{
		RefSpecs: []config.RefSpec{"refs/heads/master:refs/heads/branch"},
		Force:    true,
	})
	s.NoError(err)

	newRef, err := dstSto.Reference(plumbing.ReferenceName("refs/heads/branch"))
	s.NoError(err)
	s.NotEqual(oldRef, newRef)
}

func (s *RemoteSuite) TestPushForceWithLease_success() {
	testCases := []struct {
		desc           string
		forceWithLease ForceWithLease
	}{
		{
			desc:           "no arguments",
			forceWithLease: ForceWithLease{},
		},
		{
			desc: "ref name",
			forceWithLease: ForceWithLease{
				RefName: plumbing.ReferenceName("refs/heads/branch"),
			},
		},
		{
			desc: "ref name and sha",
			forceWithLease: ForceWithLease{
				RefName: plumbing.ReferenceName("refs/heads/branch"),
				Hash:    plumbing.NewHash("e8d3ffab552895c19b9fcf7aa264d277cde33881"),
			},
		},
	}

	for _, tc := range testCases {
		s.T().Log("Executing test cases:", tc.desc)

		f := fixtures.Basic().One()
		dotgit, dotgitErr := f.DotGit()
		s.Require().NoError(dotgitErr)
		sto := filesystem.NewStorage(dotgit, cache.NewObjectLRUDefault())
		defer func() { _ = sto.Close() }()

		dstFs, dstErr := f.DotGit(fixtures.WithTargetDir(s.T().TempDir))
		s.Require().NoError(dstErr)
		dstSto := filesystem.NewStorage(dstFs, cache.NewObjectLRUDefault())
		defer func() { _ = dstSto.Close() }()

		newCommit := plumbing.NewHashReference(
			"refs/heads/branch", plumbing.NewHash("35e85108805c84807bc66a02d91535e1e24b38b9"),
		)
		s.Nil(sto.SetReference(newCommit))

		ref, err := sto.Reference("refs/heads/branch")
		s.NoError(err)
		s.T().Log(ref.String())

		r := NewRemote(sto, &config.RemoteConfig{
			Name: DefaultRemoteName,
			URLs: []string{dstFs.Root()},
		})

		oldRef, err := dstSto.Reference("refs/heads/branch")
		s.NoError(err)
		s.NotNil(oldRef)

		s.NoError(r.Push(&PushOptions{
			RefSpecs:       []config.RefSpec{"refs/heads/branch:refs/heads/branch"},
			ForceWithLease: &ForceWithLease{},
		}))

		newRef, err := dstSto.Reference("refs/heads/branch")
		s.NoError(err)
		s.Equal(newCommit, newRef)
	}
}

func (s *RemoteSuite) TestPushForceWithLease_failure() {
	testCases := []struct {
		desc           string
		forceWithLease ForceWithLease
	}{
		{
			desc:           "no arguments",
			forceWithLease: ForceWithLease{},
		},
		{
			desc: "ref name",
			forceWithLease: ForceWithLease{
				RefName: plumbing.ReferenceName("refs/heads/branch"),
			},
		},
		{
			desc: "ref name and sha",
			forceWithLease: ForceWithLease{
				RefName: plumbing.ReferenceName("refs/heads/branch"),
				Hash:    plumbing.NewHash("152175bf7e5580299fa1f0ba41ef6474cc043b70"),
			},
		},
	}

	for _, tc := range testCases {
		s.T().Log("Executing test cases:", tc.desc)

		f := fixtures.Basic().One()
		dotgit, dotgitErr := f.DotGit()
		s.Require().NoError(dotgitErr)
		sto := filesystem.NewStorage(dotgit, cache.NewObjectLRUDefault())
		defer func() { _ = sto.Close() }()
		s.NoError(sto.SetReference(
			plumbing.NewHashReference(
				"refs/heads/branch", plumbing.NewHash("35e85108805c84807bc66a02d91535e1e24b38b9"),
			),
		))

		dstFs, dstErr := f.DotGit(fixtures.WithTargetDir(s.T().TempDir))
		s.Require().NoError(dstErr)
		dstSto := filesystem.NewStorage(dstFs, cache.NewObjectLRUDefault())
		defer func() { _ = dstSto.Close() }()
		s.NoError(dstSto.SetReference(
			plumbing.NewHashReference(
				"refs/heads/branch", plumbing.NewHash("ad7897c0fb8e7d9a9ba41fa66072cf06095a6cfc"),
			),
		))

		r := NewRemote(sto, &config.RemoteConfig{
			Name: DefaultRemoteName,
			URLs: []string{dstFs.Root()},
		})

		oldRef, err := dstSto.Reference("refs/heads/branch")
		s.NoError(err)
		s.NotNil(oldRef)

		err = r.Push(&PushOptions{
			RefSpecs:       []config.RefSpec{"refs/heads/branch:refs/heads/branch"},
			ForceWithLease: &ForceWithLease{},
		})

		s.ErrorContains(err, "non-fast-forward update: refs/heads/branch")

		newRef, err := dstSto.Reference("refs/heads/branch")
		s.NoError(err)
		s.NotEqual(plumbing.NewHash("35e85108805c84807bc66a02d91535e1e24b38b9"), newRef)
	}
}

func (s *RemoteSuite) TestPushWildcardIgnoresMalformedLocalReferences() {
	for _, prune := range []bool{false, true} {
		s.Run(fmt.Sprintf("prune=%t", prune), func() {
			srcFs, err := fixtures.Basic().One().DotGit(fixtures.WithTargetDir(s.T().TempDir))
			s.Require().NoError(err)
			src, err := Open(filesystem.NewStorage(srcFs, cache.NewObjectLRUDefault()), nil)
			s.Require().NoError(err)
			defer func() { _ = src.Close() }()
			head, err := src.Reference(plumbing.NewBranchReferenceName("master"), true)
			s.Require().NoError(err)
			invalid := []string{"main.lock", ".hidden", "bad~name", "a..b"}
			if runtime.GOOS != "windows" {
				invalid = append(invalid, "a\\b", "a\x01b")
			}
			for _, name := range append(append([]string(nil), invalid...), "@", "-foo") {
				s.Require().NoError(util.WriteFile(srcFs, srcFs.Join("refs", "heads", name),
					[]byte(head.Hash().String()+"\n"), 0o644))
			}

			dstDir := s.T().TempDir()
			dst, err := PlainClone(dstDir, &CloneOptions{URL: srcFs.Root(), Bare: true})
			s.Require().NoError(err)
			defer func() { _ = dst.Close() }()
			for _, name := range []string{"@", "-foo"} {
				s.Require().NoError(dst.Storer.RemoveReference(plumbing.NewBranchReferenceName(name)))
			}
			s.Require().NoError(dst.Storer.SetReference(plumbing.NewHashReference(plumbing.NewBranchReferenceName("gone"), head.Hash())))
			remote := NewRemote(src.Storer, &config.RemoteConfig{Name: "target", URLs: []string{dstDir}})
			s.Require().NoError(remote.Push(&PushOptions{
				RemoteName: "target", RefSpecs: []config.RefSpec{"refs/heads/*:refs/heads/*"}, Prune: prune,
			}))
			for _, name := range []string{"master", "@", "-foo"} {
				ref, err := dst.Reference(plumbing.NewBranchReferenceName(name), false)
				s.Require().NoError(err)
				s.Equal(head.Hash(), ref.Hash())
			}
			_, err = dst.Reference(plumbing.NewBranchReferenceName("gone"), false)
			if prune {
				s.ErrorIs(err, plumbing.ErrReferenceNotFound)
			} else {
				s.NoError(err)
			}
			iter, err := dst.References()
			s.Require().NoError(err)
			s.Require().NoError(iter.ForEach(func(ref *plumbing.Reference) error {
				s.NoError(ref.Name().Validate())
				return nil
			}))
			for _, name := range invalid {
				_, err := srcFs.Stat(srcFs.Join("refs", "heads", name))
				s.NoError(err)
			}
		})
	}
}

func (s *RemoteSuite) TestPushRejectsMalformedMappedDestinations() {
	srcFs, err := fixtures.Basic().One().DotGit(fixtures.WithMemFS())
	s.Require().NoError(err)
	src := filesystem.NewStorage(srcFs, cache.NewObjectLRUDefault())
	head, err := src.Reference(plumbing.NewBranchReferenceName("master"))
	s.Require().NoError(err)
	for _, spec := range []config.RefSpec{
		"refs/heads/master:refs/heads/main.lock",
		"refs/heads/master:refs/heads/bad\nname",
		"refs/heads/*:refs/heads/*.lock",
		config.RefSpec(head.Hash().String() + ":refs/heads/main.lock"),
	} {
		s.Run(spec.String(), func() {
			dir := s.T().TempDir()
			dst, err := PlainInit(dir, true)
			s.Require().NoError(err)
			defer func() { _ = dst.Close() }()
			remote := NewRemote(src, &config.RemoteConfig{Name: DefaultRemoteName, URLs: []string{dir}})
			err = remote.Push(&PushOptions{RefSpecs: []config.RefSpec{
				"refs/heads/master:refs/heads/allowed", spec,
			}})
			s.ErrorIs(err, plumbing.ErrInvalidReferenceName)
			iter, err := dst.References()
			s.Require().NoError(err)
			s.Require().NoError(iter.ForEach(func(ref *plumbing.Reference) error {
				s.Equal(plumbing.HEAD, ref.Name())
				return nil
			}))
		})
	}
}

func (s *RemoteSuite) TestPushRejectsExplicitMalformedSourceBeforePrune() {
	srcFs, err := fixtures.Basic().One().DotGit(fixtures.WithMemFS())
	s.Require().NoError(err)
	src := filesystem.NewStorage(srcFs, cache.NewObjectLRUDefault())
	head, err := src.Reference(plumbing.NewBranchReferenceName("master"))
	s.Require().NoError(err)
	for _, name := range []string{"main.lock", ".hidden", "bad~name", "a..b"} {
		fullName := plumbing.NewBranchReferenceName(name)
		s.Require().NoError(util.WriteFile(srcFs, fullName.String(), []byte(head.Hash().String()+"\n"), 0o644))
		for _, prune := range []bool{false, true} {
			s.Run(fmt.Sprintf("%s/prune=%t", name, prune), func() {
				dir := s.T().TempDir()
				dst, err := PlainClone(dir, &CloneOptions{URL: s.GetBasicLocalRepositoryURL(), Bare: true})
				s.Require().NoError(err)
				defer func() { _ = dst.Close() }()
				keep := plumbing.NewHashReference("refs/heads/keep", head.Hash())
				s.Require().NoError(dst.Storer.SetReference(keep))
				remote := NewRemote(src, &config.RemoteConfig{Name: DefaultRemoteName, URLs: []string{dir}})
				err = remote.Push(&PushOptions{Prune: prune, RefSpecs: []config.RefSpec{
					"refs/heads/master:refs/heads/allowed",
					config.RefSpec(fullName.String() + ":refs/heads/keep"),
				}})
				s.ErrorIs(err, plumbing.ErrInvalidReferenceName)
				ref, err := dst.Storer.Reference(keep.Name())
				s.Require().NoError(err)
				s.Equal(keep, ref)
				_, err = dst.Storer.Reference("refs/heads/allowed")
				s.ErrorIs(err, plumbing.ErrReferenceNotFound)
			})
		}
	}
}

func (s *RemoteSuite) TestPushPrune() {
	server, err := PlainClone(s.T().TempDir(), &CloneOptions{URL: s.GetBasicLocalRepositoryURL()})
	s.Require().NoError(err)
	defer func() { _ = server.Close() }()

	r, err := PlainClone(s.T().TempDir(), &CloneOptions{
		URL:  server.wt.Root(),
		Bare: true,
	})
	s.Require().NoError(err)
	defer func() { _ = r.Close() }()

	tag, err := r.Reference(plumbing.ReferenceName("refs/tags/v1.0.0"), true)
	s.NoError(err)

	err = r.DeleteTag("v1.0.0")
	s.NoError(err)

	remote, err := r.Remote(DefaultRemoteName)
	s.NoError(err)

	ref, err := r.Reference(plumbing.ReferenceName("refs/heads/master"), true)
	s.NoError(err)

	err = remote.Push(&PushOptions{
		RefSpecs: []config.RefSpec{
			config.RefSpec("refs/heads/*:refs/heads/*"),
		},
		Prune: true,
	})
	s.ErrorIs(err, NoErrAlreadyUpToDate)

	AssertReferences(s.T(), server, map[string]string{
		"refs/tags/v1.0.0": tag.Hash().String(),
	})

	err = remote.Push(&PushOptions{
		RefSpecs: []config.RefSpec{
			config.RefSpec("*:*"),
		},
		Prune: true,
	})
	s.NoError(err)

	AssertReferences(s.T(), server, map[string]string{
		"refs/remotes/origin/master": ref.Hash().String(),
	})

	AssertReferences(s.T(), server, map[string]string{
		"refs/remotes/origin/master": ref.Hash().String(),
	})

	_, err = server.Reference(plumbing.ReferenceName("refs/tags/v1.0.0"), true)
	s.ErrorIs(err, plumbing.ErrReferenceNotFound)
}

func (s *RemoteSuite) TestPushPruneForceRefSpec() {
	server, err := PlainClone(s.T().TempDir(), &CloneOptions{URL: s.GetBasicLocalRepositoryURL()})
	s.Require().NoError(err)
	defer func() { _ = server.Close() }()

	r, err := PlainClone(s.T().TempDir(), &CloneOptions{
		URL:  server.wt.Root(),
		Bare: true,
	})
	s.Require().NoError(err)
	defer func() { _ = r.Close() }()

	remote, err := r.Remote(DefaultRemoteName)
	s.NoError(err)

	ref, err := r.Reference(plumbing.ReferenceName("refs/heads/master"), true)
	s.NoError(err)

	// Prune with a force refspec: refs that exist locally must survive on the
	// remote. A buggy Reverse() moved the "+" into the destination pattern,
	// making the prune-side local lookup miss every ref and delete the whole
	// remote.
	err = remote.Push(&PushOptions{
		RefSpecs: []config.RefSpec{
			config.RefSpec("+refs/heads/*:refs/heads/*"),
		},
		Prune: true,
	})
	s.ErrorIs(err, NoErrAlreadyUpToDate)

	AssertReferences(s.T(), server, map[string]string{
		"refs/heads/master": ref.Hash().String(),
	})
}

func (s *RemoteSuite) TestPushNewReference() {
	server, err := PlainClone(s.T().TempDir(), &CloneOptions{URL: s.GetBasicLocalRepositoryURL()})
	s.Require().NoError(err)
	defer func() { _ = server.Close() }()

	r, err := PlainClone(s.T().TempDir(), &CloneOptions{
		URL:  server.wt.Root(),
		Bare: true,
	})
	s.Require().NoError(err)
	defer func() { _ = r.Close() }()

	remote, err := r.Remote(DefaultRemoteName)
	s.NoError(err)

	ref, err := r.Reference(plumbing.ReferenceName("refs/heads/master"), true)
	s.NoError(err)

	err = remote.Push(&PushOptions{RefSpecs: []config.RefSpec{
		"refs/heads/master:refs/heads/branch2",
	}})
	s.NoError(err)

	AssertReferences(s.T(), server, map[string]string{
		"refs/heads/branch2": ref.Hash().String(),
	})

	AssertReferences(s.T(), r, map[string]string{
		"refs/remotes/origin/branch2": ref.Hash().String(),
	})
}

func (s *RemoteSuite) TestPushNewReferenceAndDeleteInBatch() {
	server, err := PlainClone(s.T().TempDir(), &CloneOptions{URL: s.GetBasicLocalRepositoryURL()})
	s.Require().NoError(err)
	defer func() { _ = server.Close() }()

	r, err := PlainClone(s.T().TempDir(), &CloneOptions{
		URL:  server.wt.Root(),
		Bare: true,
	})
	s.NoError(err)
	defer func() { _ = r.Close() }()

	remote, err := r.Remote(DefaultRemoteName)
	s.NoError(err)

	ref, err := r.Reference(plumbing.ReferenceName("refs/heads/master"), true)
	s.NoError(err)

	err = remote.Push(&PushOptions{RefSpecs: []config.RefSpec{
		"refs/heads/master:refs/heads/branch2",
		":refs/heads/branch",
	}})
	s.NoError(err)

	AssertReferences(s.T(), server, map[string]string{
		"refs/heads/branch2": ref.Hash().String(),
	})

	AssertReferences(s.T(), r, map[string]string{
		"refs/remotes/origin/branch2": ref.Hash().String(),
	})

	_, err = server.Storer.Reference(plumbing.ReferenceName("refs/heads/branch"))
	s.ErrorIs(err, plumbing.ErrReferenceNotFound)
}

func (s *RemoteSuite) TestPushInvalidEndpoint() {
	r := NewRemote(nil, &config.RemoteConfig{Name: "foo", URLs: []string{"http://\\"}})
	err := r.Push(&PushOptions{RemoteName: "foo"})
	s.ErrorContains(err, "invalid character")
}

func (s *RemoteSuite) TestPushNonExistentEndpoint() {
	r := NewRemote(nil, &config.RemoteConfig{Name: "foo", URLs: []string{"ssh://non-existent/foo.git"}})
	err := r.Push(&PushOptions{})
	s.NotNil(err)
}

func (s *RemoteSuite) TestPushOverriddenEndpoint() {
	r := NewRemote(nil, &config.RemoteConfig{Name: "origin", URLs: []string{"http://perfectly-valid-url.example.com"}})
	err := r.Push(&PushOptions{RemoteURL: "http://\\"})
	s.ErrorContains(err, "invalid character")
}

func (s *RemoteSuite) TestPushInvalidSchemaEndpoint() {
	r := NewRemote(nil, &config.RemoteConfig{Name: "origin", URLs: []string{"qux://foo"}})
	err := r.Push(&PushOptions{})
	s.ErrorContains(err, "unsupported scheme")
}

func (s *RemoteSuite) TestPushInvalidFetchOptions() {
	r := NewRemote(nil, &config.RemoteConfig{Name: "foo", URLs: []string{"qux://foo"}})
	invalid := config.RefSpec("^*$ñ")
	err := r.Push(&PushOptions{RefSpecs: []config.RefSpec{invalid}})
	s.ErrorIs(err, config.ErrRefSpecMalformedSeparator)
}

func (s *RemoteSuite) TestPushInvalidRefSpec() {
	r := NewRemote(nil, &config.RemoteConfig{
		Name: DefaultRemoteName,
		URLs: []string{"some-url"},
	})

	rs := config.RefSpec("^*$**")
	err := r.Push(&PushOptions{
		RefSpecs: []config.RefSpec{rs},
	})
	s.ErrorIs(err, config.ErrRefSpecMalformedSeparator)
}

func (s *RemoteSuite) TestPushWrongRemoteName() {
	r := NewRemote(nil, &config.RemoteConfig{
		Name: DefaultRemoteName,
		URLs: []string{"some-url"},
	})

	err := r.Push(&PushOptions{
		RemoteName: "other-remote",
	})
	s.ErrorContains(err, "remote names don't match")
}

func (s *RemoteSuite) TestGetHaves() {
	f := fixtures.Basic().One()
	dotgit, dotgitErr := f.DotGit()
	s.Require().NoError(dotgitErr)
	sto := filesystem.NewStorage(dotgit, cache.NewObjectLRUDefault())
	defer func() { _ = sto.Close() }()

	localRefs := []*plumbing.Reference{
		// Exists
		plumbing.NewReferenceFromStrings(
			"foo",
			"b029517f6300c2da0f4b651b8642506cd6aaf45d",
		),
		// Exists
		plumbing.NewReferenceFromStrings(
			"bar",
			"b8e471f58bcbca63b07bda20e428190409c2db47",
		),
		// Doesn't Exist
		plumbing.NewReferenceFromStrings(
			"qux",
			"0000000",
		),
	}

	l, err := getHaves(localRefs, memory.NewStorage(), sto, 0)
	s.NoError(err)
	s.Len(l, 2)
}

func (s *RemoteSuite) TestList() {
	repo := fixtures.Basic().One()
	remote := NewRemote(memory.NewStorage(), &config.RemoteConfig{
		Name: DefaultRemoteName,
		URLs: []string{repo.URL},
	})

	refs, err := remote.List(&ListOptions{})
	s.NoError(err)

	expected := []*plumbing.Reference{
		plumbing.NewSymbolicReference("HEAD", "refs/heads/master"),
		plumbing.NewReferenceFromStrings("refs/heads/master", "6ecf0ef2c2dffb796033e5a02219af86ec6584e5"),
		plumbing.NewReferenceFromStrings("refs/heads/branch", "e8d3ffab552895c19b9fcf7aa264d277cde33881"),
		plumbing.NewReferenceFromStrings("refs/pull/1/head", "b8e471f58bcbca63b07bda20e428190409c2db47"),
		plumbing.NewReferenceFromStrings("refs/pull/2/head", "9632f02833b2f9613afb5e75682132b0b22e4a31"),
		plumbing.NewReferenceFromStrings("refs/pull/2/merge", "c37f58a130ca555e42ff96a071cb9ccb3f437504"),
	}
	s.Len(expected, len(refs))
	for _, e := range expected {
		found := false
		for _, r := range refs {
			if r.Name() == e.Name() {
				found = true
				s.Equal(e, r)
			}
		}
		s.True(found)
	}
}

func (s *RemoteSuite) TestListPeeling() {
	remote := NewRemote(memory.NewStorage(), &config.RemoteConfig{
		Name: DefaultRemoteName,
		URLs: []string{"https://github.com/git-fixtures/tags.git"},
	})

	for _, tc := range []struct {
		peelingOption   PeelingOption
		expectPeeled    bool
		expectNonPeeled bool
	}{
		{peelingOption: AppendPeeled, expectPeeled: true, expectNonPeeled: true},
		{peelingOption: IgnorePeeled, expectPeeled: false, expectNonPeeled: true},
		{peelingOption: OnlyPeeled, expectPeeled: true, expectNonPeeled: false},
	} {
		refs, err := remote.List(&ListOptions{
			PeelingOption: tc.peelingOption,
		})
		s.NoError(err)
		s.True(len(refs) > 0)

		foundPeeled, foundNonPeeled := false, false
		for _, ref := range refs {
			if strings.HasSuffix(ref.Name().String(), peeledSuffix) {
				foundPeeled = true
			} else {
				foundNonPeeled = true
			}
		}

		comment := fmt.Sprintf("PeelingOption: %v", tc.peelingOption)
		s.Equal(tc.expectPeeled, foundPeeled, comment)
		s.Equal(tc.expectNonPeeled, foundNonPeeled, comment)
	}
}

func (s *RemoteSuite) TestListTimeout() {
	// Create a server that blocks until the request context is done
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	remote := NewRemote(memory.NewStorage(), &config.RemoteConfig{
		Name: DefaultRemoteName,
		URLs: []string{srv.URL},
	})

	_, err := remote.ListContext(ctx, &ListOptions{})
	s.ErrorIs(err, context.DeadlineExceeded)
}

/*
func (s *RemoteSuite) TestUpdateShallows() {
	hashes := []plumbing.Hash{
		plumbing.NewHash("0000000000000000000000000000000000000001"),
		plumbing.NewHash("0000000000000000000000000000000000000002"),
		plumbing.NewHash("0000000000000000000000000000000000000003"),
		plumbing.NewHash("0000000000000000000000000000000000000004"),
		plumbing.NewHash("0000000000000000000000000000000000000005"),
		plumbing.NewHash("0000000000000000000000000000000000000006"),
	}

	tests := []struct {
		hashes []plumbing.Hash
		result []plumbing.Hash
	}{
		// add to empty shallows
		{hashes[0:2], hashes[0:2]},
		// add new hashes
		{hashes[2:4], hashes[0:4]},
		// add some hashes already in shallow list
		{hashes[2:6], hashes[0:6]},
		// add all hashes
		{hashes[0:6], hashes[0:6]},
		// add empty list
		{nil, hashes[0:6]},
	}

	remote := NewRemote(memory.NewStorage(), &config.RemoteConfig{
		Name: DefaultRemoteName,
	})

	shallows, err := remote.s.Shallow()
	s.NoError(err)
	s.Len(shallows, 0)

	resp := new(transport.FetchRequest)
	o := &FetchOptions{
		Depth: 1,
	}

	for _, t := range tests {
		resp.Shallows = t.hashes
		err = remote.updateShallow(o, resp)
		s.NoError(err)

		shallow, err := remote.s.Shallow()
		s.NoError(err)
		s.Len(t.result, len(shallow))
		s.Equal(t.result, shallow)
	}
}
*/

func (s *RemoteSuite) TestUseRefDeltas() {
	url := s.T().TempDir()
	server, err := PlainInit(url, true)
	s.NoError(err)
	defer func() { _ = server.Close() }()

	fs, err := fixtures.ByURL("https://github.com/git-fixtures/tags.git").One().DotGit()
	s.Require().NoError(err)
	sto := filesystem.NewStorage(fs, cache.NewObjectLRUDefault())
	defer func() { _ = sto.Close() }()

	r := NewRemote(sto, &config.RemoteConfig{
		Name: DefaultRemoteName,
		URLs: []string{url},
	})

	ar := &packp.AdvRefs{}

	ar.Capabilities.Add(capability.OFSDelta)
	s.False(r.useRefDeltas(ar))

	ar.Capabilities.Delete(capability.OFSDelta)
	s.True(r.useRefDeltas(ar))
}

func (s *RemoteSuite) TestPushRequireRemoteRefs() {
	f := fixtures.Basic().One()
	dotgit, dotgitErr := f.DotGit()
	s.Require().NoError(dotgitErr)
	sto := filesystem.NewStorage(dotgit, cache.NewObjectLRUDefault())
	defer func() { _ = sto.Close() }()

	dstFs, dstErr := f.DotGit(fixtures.WithTargetDir(s.T().TempDir))
	s.Require().NoError(dstErr)
	dstSto := filesystem.NewStorage(dstFs, cache.NewObjectLRUDefault())
	defer func() { _ = dstSto.Close() }()

	url := dstFs.Root()
	r := NewRemote(sto, &config.RemoteConfig{
		Name: DefaultRemoteName,
		URLs: []string{url},
	})

	oldRef, err := dstSto.Reference(plumbing.ReferenceName("refs/heads/branch"))
	s.NoError(err)
	s.NotNil(oldRef)

	otherRef, err := dstSto.Reference(plumbing.ReferenceName("refs/heads/master"))
	s.NoError(err)
	s.NotNil(otherRef)

	err = r.Push(&PushOptions{
		RefSpecs:          []config.RefSpec{"refs/heads/master:refs/heads/branch"},
		RequireRemoteRefs: []config.RefSpec{config.RefSpec(otherRef.Hash().String() + ":refs/heads/branch")},
	})
	s.ErrorContains(err, "remote ref refs/heads/branch required to be 6ecf0ef2c2dffb796033e5a02219af86ec6584e5 but is e8d3ffab552895c19b9fcf7aa264d277cde33881")

	newRef, err := dstSto.Reference(plumbing.ReferenceName("refs/heads/branch"))
	s.NoError(err)
	s.Equal(oldRef, newRef)

	err = r.Push(&PushOptions{
		RefSpecs:          []config.RefSpec{"refs/heads/master:refs/heads/branch"},
		RequireRemoteRefs: []config.RefSpec{config.RefSpec(oldRef.Hash().String() + ":refs/heads/branch")},
	})
	s.ErrorContains(err, "non-fast-forward update: ")

	newRef, err = dstSto.Reference(plumbing.ReferenceName("refs/heads/branch"))
	s.NoError(err)
	s.Equal(oldRef, newRef)

	err = r.Push(&PushOptions{
		RefSpecs:          []config.RefSpec{"refs/heads/master:refs/heads/branch"},
		RequireRemoteRefs: []config.RefSpec{config.RefSpec(oldRef.Hash().String() + ":refs/heads/branch")},
		Force:             true,
	})
	s.NoError(err)

	newRef, err = dstSto.Reference(plumbing.ReferenceName("refs/heads/branch"))
	s.NoError(err)
	s.NotEqual(oldRef, newRef)
}

func (s *RemoteSuite) TestFetchPrune() {
	url := s.T().TempDir()
	urlRepo, err := PlainClone(url, &CloneOptions{
		URL:  s.GetBasicLocalRepositoryURL(),
		Bare: true,
	})
	s.Require().NoError(err)
	defer func() { _ = urlRepo.Close() }()

	dir := s.T().TempDir()
	r, err := PlainClone(dir, &CloneOptions{
		URL:  url,
		Bare: true,
	})
	s.NoError(err)
	defer func() { _ = r.Close() }()

	remote, err := r.Remote(DefaultRemoteName)
	s.NoError(err)

	ref, err := r.Reference(plumbing.ReferenceName("refs/heads/master"), true)
	s.NoError(err)

	err = remote.Push(&PushOptions{RefSpecs: []config.RefSpec{
		"refs/heads/master:refs/heads/branch",
	}})
	s.NoError(err)

	dirSave := s.T().TempDir()
	rSave, err := PlainClone(dirSave, &CloneOptions{
		URL:  url,
		Bare: true,
	})
	s.NoError(err)
	defer func() { _ = rSave.Close() }()

	AssertReferences(s.T(), rSave, map[string]string{
		"refs/remotes/origin/branch": ref.Hash().String(),
	})

	err = remote.Push(&PushOptions{RefSpecs: []config.RefSpec{
		":refs/heads/branch",
	}})
	s.NoError(err)

	AssertReferences(s.T(), rSave, map[string]string{
		"refs/remotes/origin/branch": ref.Hash().String(),
	})

	err = rSave.Fetch(&FetchOptions{Prune: true})
	s.NoError(err)

	_, err = rSave.Reference("refs/remotes/origin/branch", true)
	s.ErrorContains(err, "reference not found")
}

func (s *RemoteSuite) TestFetchPruneTags() {
	url := s.T().TempDir()
	urlRepo, err := PlainClone(url, &CloneOptions{
		URL:  s.GetBasicLocalRepositoryURL(),
		Bare: true,
	})
	s.Require().NoError(err)
	defer func() { _ = urlRepo.Close() }()

	dir := s.T().TempDir()
	r, err := PlainClone(dir, &CloneOptions{
		URL:  url,
		Bare: true,
	})
	s.NoError(err)
	defer func() { _ = r.Close() }()

	remote, err := r.Remote(DefaultRemoteName)
	s.NoError(err)

	ref, err := r.Reference(plumbing.ReferenceName("refs/heads/master"), true)
	s.NoError(err)

	err = remote.Push(&PushOptions{RefSpecs: []config.RefSpec{
		"refs/heads/master:refs/tags/v1",
	}})
	s.NoError(err)

	dirSave := s.T().TempDir()
	rSave, err := PlainClone(dirSave, &CloneOptions{
		URL:  url,
		Bare: true,
	})
	s.NoError(err)
	defer func() { _ = rSave.Close() }()

	AssertReferences(s.T(), rSave, map[string]string{
		"refs/tags/v1": ref.Hash().String(),
	})

	err = remote.Push(&PushOptions{RefSpecs: []config.RefSpec{
		":refs/tags/v1",
	}})
	s.NoError(err)

	AssertReferences(s.T(), rSave, map[string]string{
		"refs/tags/v1": ref.Hash().String(),
	})

	err = rSave.Fetch(&FetchOptions{Prune: true, RefSpecs: []config.RefSpec{"refs/tags/*:refs/tags/*"}})
	s.NoError(err)

	_, err = rSave.Reference("refs/tags/v1", true)
	s.ErrorContains(err, "reference not found")
}

func (s *RemoteSuite) TestCanPushShasToReference() {
	d := s.T().TempDir()

	// remote currently forces a plain path for path based remotes inside the PushContext function.
	// This makes it impossible, in the current state to use memfs.
	// For the sake of readability, use the same osFS everywhere and use plain git repositories on temporary files
	remote, err := PlainInit(filepath.Join(d, "remote"), true)
	s.NoError(err)
	s.NotNil(remote)
	defer func() { _ = remote.Close() }()

	repo, err := PlainInit(filepath.Join(d, "repo"), false)
	s.NoError(err)
	s.NotNil(repo)
	defer func() { _ = repo.Close() }()

	sha := CommitNewFile(s.T(), repo, "README.md")

	gitremote, err := repo.CreateRemote(&config.RemoteConfig{
		Name: "local",
		URLs: []string{filepath.Join(d, "remote")},
	})
	s.NoError(err)
	if err != nil {
		return
	}

	err = gitremote.Push(&PushOptions{
		RemoteName: "local",
		RefSpecs: []config.RefSpec{
			// TODO: check with short hashes that this is still respected
			config.RefSpec(sha.String() + ":refs/heads/branch"),
		},
	})
	s.NoError(err)
	if err != nil {
		return
	}

	ref, err := remote.Reference(plumbing.ReferenceName("refs/heads/branch"), false)
	s.NoError(err)
	if err != nil {
		return
	}
	s.Equal(sha.String(), ref.Hash().String())
}

func (s *RemoteSuite) TestFetchAfterShallowClone() {
	tempDir := s.T().TempDir()
	remoteURL := filepath.Join(tempDir, "remote")
	repoDir := filepath.Join(tempDir, "repo")

	// Create a new repo and add more than 1 commit (so we can have a shallow commit)
	remote, err := PlainInit(remoteURL, false)
	s.Require().NoError(err)
	s.Require().NotNil(remote)
	defer func() { _ = remote.Close() }()

	_ = CommitNewFile(s.T(), remote, "File1")
	_ = CommitNewFile(s.T(), remote, "File2")

	// Clone the repo with a depth of 1
	repo, err := PlainClone(repoDir, &CloneOptions{
		URL:           remoteURL,
		Depth:         1,
		Tags:          plumbing.NoTags,
		SingleBranch:  true,
		ReferenceName: "master",
	})
	s.NoError(err)
	defer func() { _ = repo.Close() }()

	// Add new commits to the origin (more than 1 so that our next test hits a missing commit)
	_ = CommitNewFile(s.T(), remote, "File3")
	sha4 := CommitNewFile(s.T(), remote, "File4")

	// Try fetch with depth of 1 again (note, we need to ensure no remote branch remains pointing at the old commit)
	r, err := repo.Remote(DefaultRemoteName)
	s.NoError(err)
	s.testFetch(r, &FetchOptions{
		Depth: 2,
		Tags:  plumbing.NoTags,

		RefSpecs: []config.RefSpec{
			"+refs/heads/master:refs/heads/master",
			"+refs/heads/master:refs/remotes/origin/master",
		},
	}, []*plumbing.Reference{
		plumbing.NewReferenceFromStrings("refs/heads/master", sha4.String()),
		plumbing.NewReferenceFromStrings("refs/remotes/origin/master", sha4.String()),
		plumbing.NewSymbolicReference("HEAD", "refs/heads/master"),
	})

	// Add another commit to the origin
	sha5 := CommitNewFile(s.T(), remote, "File5")

	// Try fetch with depth of 2 this time (to reach a commit that we don't have locally)
	r, err = repo.Remote(DefaultRemoteName)
	s.NoError(err)
	s.testFetch(r, &FetchOptions{
		Depth: 1,
		Tags:  plumbing.NoTags,

		RefSpecs: []config.RefSpec{
			"+refs/heads/master:refs/heads/master",
			"+refs/heads/master:refs/remotes/origin/master",
		},
	}, []*plumbing.Reference{
		plumbing.NewReferenceFromStrings("refs/heads/master", sha5.String()),
		plumbing.NewReferenceFromStrings("refs/remotes/origin/master", sha5.String()),
		plumbing.NewSymbolicReference("HEAD", "refs/heads/master"),
	})
}

// TestFetchAfterShallowClone_NoForceRefspec is a regression test for
// https://github.com/go-git/go-git/issues/207.
//
// A depth-limited fetch over a plain refspec leaves the new tip's history
// truncated, so ancestry cannot be proven and git rejects the update as a
// non-fast-forward. The walk must stop at the boundary instead of failing with
// plumbing.ErrObjectNotFound on the absent intermediate commits.
func (s *RemoteSuite) TestFetchAfterShallowClone_NoForceRefspec() {
	tempDir := s.T().TempDir()
	remoteURL := filepath.Join(tempDir, "remote")
	repoDir := filepath.Join(tempDir, "repo")

	remoteRepo, err := PlainInit(remoteURL, false)
	s.Require().NoError(err)
	defer func() { _ = remoteRepo.Close() }()
	_ = CommitNewFile(s.T(), remoteRepo, "File1")
	shallowTip := CommitNewFile(s.T(), remoteRepo, "File2")

	repo, err := PlainClone(repoDir, &CloneOptions{
		URL:           remoteURL,
		Depth:         1,
		Tags:          plumbing.NoTags,
		SingleBranch:  true,
		ReferenceName: "master",
	})
	s.Require().NoError(err)
	defer func() { _ = repo.Close() }()

	_ = CommitNewFile(s.T(), remoteRepo, "File3")
	_ = CommitNewFile(s.T(), remoteRepo, "File4")

	r, err := repo.Remote(DefaultRemoteName)
	s.Require().NoError(err)

	err = r.Fetch(&FetchOptions{
		Depth: 1,
		Tags:  plumbing.NoTags,
		RefSpecs: []config.RefSpec{
			"refs/heads/master:refs/heads/master",
			"refs/heads/master:refs/remotes/origin/master",
		},
	})
	// The rejected update is reported, not a missing object.
	s.Require().ErrorIs(err, ErrForceNeeded)

	head, err := repo.Reference(plumbing.NewBranchReferenceName("master"), true)
	s.Require().NoError(err)
	s.Equal(shallowTip, head.Hash(), "local master must not move over truncated history")
}

// dependentBoundaryFixture is the graph from
// https://github.com/go-git/go-git/issues/2367: a depth-one fetch of two
// branches whose tips are base and a child of base records both as shallow
// boundaries, so one boundary is the parent of another.
type dependentBoundaryFixture struct {
	remote  *Repository
	local   *Repository
	tree    plumbing.Hash
	base    plumbing.Hash
	blocker plumbing.Hash
	clock   time.Time
}

func (s *RemoteSuite) newDependentBoundaryFixture() *dependentBoundaryFixture {
	tempDir := s.T().TempDir()
	remoteURL := filepath.Join(tempDir, "remote")

	remoteRepo, err := PlainInit(remoteURL, true)
	s.Require().NoError(err)
	s.T().Cleanup(func() { _ = remoteRepo.Close() })

	clock := time.Unix(1700000000, 0).UTC()
	tree := writeEmptyTree(s.T(), remoteRepo)
	writeCommitToRef(s.T(), remoteRepo, "refs/heads/base", tree, clock)
	base := writeCommitToRef(s.T(), remoteRepo, "refs/heads/base", tree, clock.Add(time.Second))
	s.Require().NoError(remoteRepo.Storer.SetReference(
		plumbing.NewHashReference("refs/heads/target", base),
	))
	s.Require().NoError(remoteRepo.Storer.SetReference(
		plumbing.NewHashReference("refs/heads/blocker", base),
	))
	blocker := writeCommitToRef(s.T(), remoteRepo, "refs/heads/blocker", tree, clock.Add(2*time.Second))
	s.Require().NoError(remoteRepo.Storer.SetReference(
		plumbing.NewSymbolicReference(plumbing.HEAD, "refs/heads/base"),
	))

	repo, err := PlainInit(filepath.Join(tempDir, "repo"), false)
	s.Require().NoError(err)
	s.T().Cleanup(func() { _ = repo.Close() })

	_, err = repo.CreateRemote(&config.RemoteConfig{
		Name: DefaultRemoteName,
		URLs: []string{remoteURL},
	})
	s.Require().NoError(err)

	err = repo.Fetch(&FetchOptions{
		Depth: 1,
		Tags:  plumbing.NoTags,
		RefSpecs: []config.RefSpec{
			"+refs/heads/target:refs/remotes/origin/target",
			"+refs/heads/blocker:refs/remotes/origin/blocker",
		},
	})
	s.Require().NoError(err)

	shallows, err := repo.Storer.Shallow()
	s.Require().NoError(err)
	s.Require().ElementsMatch([]plumbing.Hash{base, blocker}, shallows)

	return &dependentBoundaryFixture{
		remote:  remoteRepo,
		local:   repo,
		tree:    tree,
		base:    base,
		blocker: blocker,
		clock:   clock,
	}
}

// TestPushToShallowBoundaryWithDependentBoundary is a regression test for
// https://github.com/go-git/go-git/issues/2367.
//
// git grafts a boundary's parents away but keeps the boundary itself
// reachable, so a child of it is still a fast-forward.
func (s *RemoteSuite) TestPushToShallowBoundaryWithDependentBoundary() {
	f := s.newDependentBoundaryFixture()

	s.Require().NoError(f.local.Storer.SetReference(
		plumbing.NewHashReference("refs/heads/target", f.base),
	))
	child := writeCommitToRef(s.T(), f.local, "refs/heads/target", f.tree, f.clock.Add(3*time.Second))

	err := f.local.Push(&PushOptions{
		RemoteName: DefaultRemoteName,
		RefSpecs:   []config.RefSpec{"refs/heads/target:refs/heads/target"},
	})
	s.Require().NoError(err)

	updated, err := f.remote.Reference("refs/heads/target", true)
	s.Require().NoError(err)
	s.Equal(child, updated.Hash())
}

// TestPushShallowBoundaryOverItsShallowParent asserts the rejection git gives
// for a boundary pushed over its own parent: the boundary is parentless, so
// nothing proves the parent is an ancestor.
func (s *RemoteSuite) TestPushShallowBoundaryOverItsShallowParent() {
	f := s.newDependentBoundaryFixture()

	s.Require().NoError(f.local.Storer.SetReference(
		plumbing.NewHashReference("refs/heads/blocker", f.blocker),
	))

	err := f.local.Push(&PushOptions{
		RemoteName: DefaultRemoteName,
		RefSpecs:   []config.RefSpec{"refs/heads/blocker:refs/heads/target"},
	})
	s.Require().ErrorContains(err, "non-fast-forward update: refs/heads/target")

	unchanged, err := f.remote.Reference("refs/heads/target", true)
	s.Require().NoError(err)
	s.Equal(f.base, unchanged.Hash())
}

// TestPushDivergedSiblingOfShallowBoundary asserts the rejection git gives for
// two commits that share a boundary as their only visible parent: neither is
// an ancestor of the other, so a non-force push must not overwrite the remote.
func (s *RemoteSuite) TestPushDivergedSiblingOfShallowBoundary() {
	f := s.newDependentBoundaryFixture()

	s.Require().NoError(f.remote.Storer.SetReference(
		plumbing.NewHashReference("refs/heads/target", f.blocker),
	))
	s.Require().NoError(f.local.Storer.SetReference(
		plumbing.NewHashReference("refs/heads/target", f.base),
	))
	sibling := writeCommitToRef(s.T(), f.local, "refs/heads/target", f.tree, f.clock.Add(3*time.Second))

	err := f.local.Push(&PushOptions{
		RemoteName: DefaultRemoteName,
		RefSpecs:   []config.RefSpec{"refs/heads/target:refs/heads/target"},
	})
	s.Require().ErrorContains(err, "non-fast-forward update: refs/heads/target")

	unchanged, err := f.remote.Reference("refs/heads/target", true)
	s.Require().NoError(err)
	s.Equal(f.blocker, unchanged.Hash())
	s.NotEqual(sibling, unchanged.Hash())
}

// TestPushFromStaleShallowClone asserts the rejection git gives when another
// writer advanced the remote after a depth-one clone: the remote head is not
// held locally, so nothing proves it is an ancestor.
func (s *RemoteSuite) TestPushFromStaleShallowClone() {
	tempDir := s.T().TempDir()
	remoteURL := filepath.Join(tempDir, "remote")

	remoteRepo, err := PlainInit(remoteURL, true)
	s.Require().NoError(err)
	s.T().Cleanup(func() { _ = remoteRepo.Close() })

	clock := time.Unix(1700000000, 0).UTC()
	tree := writeEmptyTree(s.T(), remoteRepo)
	writeCommitToRef(s.T(), remoteRepo, "refs/heads/master", tree, clock)
	tip := writeCommitToRef(s.T(), remoteRepo, "refs/heads/master", tree, clock.Add(time.Second))
	s.Require().NoError(remoteRepo.Storer.SetReference(
		plumbing.NewSymbolicReference(plumbing.HEAD, "refs/heads/master"),
	))

	repo, err := PlainClone(filepath.Join(tempDir, "repo"), &CloneOptions{
		URL:   remoteURL,
		Depth: 1,
		Tags:  plumbing.NoTags,
	})
	s.Require().NoError(err)
	s.T().Cleanup(func() { _ = repo.Close() })

	shallows, err := repo.Storer.Shallow()
	s.Require().NoError(err)
	s.Require().Equal([]plumbing.Hash{tip}, shallows)

	other := writeCommitToRef(s.T(), remoteRepo, "refs/heads/master", tree, clock.Add(2*time.Second))
	writeCommitToRef(s.T(), repo, "refs/heads/master", tree, clock.Add(3*time.Second))
	_, err = repo.CommitObject(other)
	s.Require().ErrorIs(err, plumbing.ErrObjectNotFound)

	err = repo.Push(&PushOptions{
		RemoteName: DefaultRemoteName,
		RefSpecs:   []config.RefSpec{"refs/heads/master:refs/heads/master"},
	})
	s.Require().ErrorContains(err, "non-fast-forward update: refs/heads/master")

	unchanged, err := remoteRepo.Reference("refs/heads/master", true)
	s.Require().NoError(err)
	s.Equal(other, unchanged.Hash())
}

// heldParentFixture holds a shallow boundary whose parent the repository also
// holds in full, which happens when one branch is fetched in full and another
// is fetched at depth one.
type heldParentFixture struct {
	remote *Repository
	local  *Repository
	tree   plumbing.Hash
	parent plumbing.Hash
	clock  time.Time
}

func (s *RemoteSuite) newHeldParentFixture() *heldParentFixture {
	tempDir := s.T().TempDir()
	remoteURL := filepath.Join(tempDir, "remote")

	remoteRepo, err := PlainInit(remoteURL, true)
	s.Require().NoError(err)
	s.T().Cleanup(func() { _ = remoteRepo.Close() })

	clock := time.Unix(1700000000, 0).UTC()
	tree := writeEmptyTree(s.T(), remoteRepo)
	parent := writeCommitToRef(s.T(), remoteRepo, "refs/heads/master", tree, clock)
	s.Require().NoError(remoteRepo.Storer.SetReference(
		plumbing.NewHashReference("refs/heads/feature", parent),
	))
	writeCommitToRef(s.T(), remoteRepo, "refs/heads/feature", tree, clock.Add(time.Second))
	s.Require().NoError(remoteRepo.Storer.SetReference(
		plumbing.NewSymbolicReference(plumbing.HEAD, "refs/heads/master"),
	))

	repo, err := PlainInit(filepath.Join(tempDir, "repo"), false)
	s.Require().NoError(err)
	s.T().Cleanup(func() { _ = repo.Close() })

	_, err = repo.CreateRemote(&config.RemoteConfig{
		Name: DefaultRemoteName,
		URLs: []string{remoteURL},
	})
	s.Require().NoError(err)

	s.Require().NoError(repo.Fetch(&FetchOptions{
		Tags:     plumbing.NoTags,
		RefSpecs: []config.RefSpec{"+refs/heads/master:refs/remotes/origin/master"},
	}))
	s.Require().NoError(repo.Fetch(&FetchOptions{
		Depth:    1,
		Tags:     plumbing.NoTags,
		RefSpecs: []config.RefSpec{"+refs/heads/feature:refs/remotes/origin/feature"},
	}))

	shallows, err := repo.Storer.Shallow()
	s.Require().NoError(err)
	s.Require().NotEmpty(shallows)
	s.Require().NotContains(shallows, parent, "the fully fetched parent must not be a boundary")

	return &heldParentFixture{
		remote: remoteRepo,
		local:  repo,
		tree:   tree,
		parent: parent,
		clock:  clock,
	}
}

// TestPushChildOfParentHeldBesideShallowBoundary covers a parent that is held
// in full while a boundary names it as its parent. git only makes the boundary
// parentless, so the held parent stays reachable on every other path and a
// child of it is a fast-forward.
func (s *RemoteSuite) TestPushChildOfParentHeldBesideShallowBoundary() {
	f := s.newHeldParentFixture()

	s.Require().NoError(f.local.Storer.SetReference(
		plumbing.NewHashReference("refs/heads/master", f.parent),
	))
	child := writeCommitToRef(s.T(), f.local, "refs/heads/master", f.tree, f.clock.Add(2*time.Second))

	err := f.local.Push(&PushOptions{
		RemoteName: DefaultRemoteName,
		RefSpecs:   []config.RefSpec{"refs/heads/master:refs/heads/master"},
	})
	s.Require().NoError(err)

	updated, err := f.remote.Reference("refs/heads/master", true)
	s.Require().NoError(err)
	s.Equal(child, updated.Hash())
}

// TestFetchChildOfParentHeldBesideShallowBoundary is the fetch side of
// TestPushChildOfParentHeldBesideShallowBoundary: the same ancestry decision
// gates a non-force refspec.
func (s *RemoteSuite) TestFetchChildOfParentHeldBesideShallowBoundary() {
	f := s.newHeldParentFixture()

	child := writeCommitToRef(s.T(), f.remote, "refs/heads/master", f.tree, f.clock.Add(2*time.Second))
	s.Require().NoError(f.local.Storer.SetReference(
		plumbing.NewHashReference("refs/heads/master", f.parent),
	))

	err := f.local.Fetch(&FetchOptions{
		Tags:     plumbing.NoTags,
		RefSpecs: []config.RefSpec{"refs/heads/master:refs/heads/master"},
	})
	s.Require().NoError(err)

	updated, err := f.local.Reference("refs/heads/master", true)
	s.Require().NoError(err)
	s.Equal(child, updated.Hash(), "a fast-forward over a held parent must be taken")
}

func TestFetchFastForwardForCustomRef(t *testing.T) {
	t.Parallel()
	customRef := "refs/custom/branch"
	// 1. Set up a remote with a URL
	remoteURL := t.TempDir()
	remoteRepo, err := PlainInit(remoteURL, true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = remoteRepo.Close() }()

	// 2. Add a commit with an empty tree to master and custom ref, also set HEAD
	emptyTreeID := writeEmptyTree(t, remoteRepo)
	writeCommitToRef(t, remoteRepo, "refs/heads/master", emptyTreeID, time.Now())
	writeCommitToRef(t, remoteRepo, customRef, emptyTreeID, time.Now())
	if err := remoteRepo.Storer.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, "refs/heads/master")); err != nil {
		t.Fatal(err)
	}

	// 3. Clone repo, then fetch the custom ref
	// Note that using custom ref in ReferenceName has an IsBranch issue
	localRepo, err := Clone(memory.NewStorage(), memfs.New(), &CloneOptions{
		URL: remoteURL,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = localRepo.Close() }()
	if err := localRepo.Fetch(&FetchOptions{
		RefSpecs: []config.RefSpec{
			config.RefSpec(fmt.Sprintf("%s:%s", customRef, customRef)),
		},
	}); err != nil {
		t.Fatal(err)
	}

	// 4. Make divergent changes
	remoteCommitID := writeCommitToRef(t, remoteRepo, customRef, emptyTreeID, time.Now())
	// Consecutive calls to writeCommitToRef with time.Now() might have the same
	// time value, explicitly set distinct ones to ensure the commit hashes
	// differ
	writeCommitToRef(t, localRepo, customRef, emptyTreeID, time.Now().Add(time.Second))

	// 5. Try to fetch with fast-forward only mode
	remote, err := localRepo.Remote(DefaultRemoteName)
	if err != nil {
		t.Fatal(err)
	}

	err = remote.Fetch(&FetchOptions{RefSpecs: []config.RefSpec{
		config.RefSpec(fmt.Sprintf("%s:%s", customRef, customRef)),
	}})
	if !errors.Is(err, ErrForceNeeded) {
		t.Errorf("expected %v, got %v", ErrForceNeeded, err)
	}

	// 6. Fetch with force
	err = remote.Fetch(&FetchOptions{RefSpecs: []config.RefSpec{
		config.RefSpec(fmt.Sprintf("+%s:%s", customRef, customRef)),
	}})
	if err != nil {
		t.Errorf("unexpected error %v", err)
	}

	// 7. Assert commit ID matches
	ref, err := localRepo.Reference(plumbing.ReferenceName(customRef), true)
	if err != nil {
		t.Fatal(err)
	}
	if remoteCommitID != ref.Hash() {
		t.Errorf("expected %s, got %s", remoteCommitID.String(), ref.Hash().String())
	}
}

// TestFetchNonFastForwardRejectedForEveryTagMode checks that a rejected
// non-fast-forward update fails the fetch whatever the tag mode, as git
// fetch --no-tags does.
func (s *RemoteSuite) TestFetchNonFastForwardRejectedForEveryTagMode() {
	for _, mode := range []struct {
		name string
		tags plumbing.TagMode
	}{{"default", plumbing.InvalidTagMode}, {"all", plumbing.AllTags}, {"none", plumbing.NoTags}} {
		s.Run(mode.name, func() {
			url := s.T().TempDir()
			upstream, err := PlainInit(url, true)
			s.Require().NoError(err)
			defer func() { _ = upstream.Close() }()

			tree := writeEmptyTree(s.T(), upstream)
			base := writeCommitToRef(s.T(), upstream, "refs/heads/master", tree, time.Unix(1, 0))
			old := writeCommitToRef(s.T(), upstream, "refs/heads/master", tree, time.Unix(2, 0))
			s.Require().NoError(upstream.Storer.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, plumbing.Master)))

			sto := memory.NewStorage()
			r := NewRemote(sto, &config.RemoteConfig{Name: DefaultRemoteName, URLs: []string{url}})
			refspec := config.RefSpec("refs/heads/master:refs/remotes/origin/master")
			s.Require().NoError(r.Fetch(&FetchOptions{Tags: mode.tags, RefSpecs: []config.RefSpec{refspec}}))

			// Force-push upstream: replace old with a sibling of it.
			s.Require().NoError(upstream.Storer.SetReference(plumbing.NewHashReference(plumbing.Master, base)))
			rewritten := writeCommitToRef(s.T(), upstream, "refs/heads/master", tree, time.Unix(3, 0))
			s.Require().NotEqual(old, rewritten)

			err = r.Fetch(&FetchOptions{Tags: mode.tags, RefSpecs: []config.RefSpec{refspec}})
			s.ErrorIs(err, ErrForceNeeded)

			ref, err := sto.Reference("refs/remotes/origin/master")
			s.Require().NoError(err)
			s.Equal(old, ref.Hash())
		})
	}
}

func writeEmptyTree(t *testing.T, repo *Repository) plumbing.Hash {
	t.Helper()

	obj := repo.Storer.NewEncodedObject()
	obj.SetType(plumbing.TreeObject)

	tree := object.Tree{Entries: nil}
	if err := tree.Encode(obj); err != nil {
		t.Fatal(err)
	}

	treeID, err := repo.Storer.SetEncodedObject(obj)
	if err != nil {
		t.Fatal(err)
	}

	return treeID
}

func writeCommitToRef(t *testing.T, repo *Repository, refName string, treeID plumbing.Hash, when time.Time) plumbing.Hash {
	t.Helper()

	ref, err := repo.Reference(plumbing.ReferenceName(refName), true)
	if err != nil {
		if errors.Is(err, plumbing.ErrReferenceNotFound) {
			if err := repo.Storer.SetReference(plumbing.NewHashReference(plumbing.ReferenceName(refName), plumbing.ZeroHash)); err != nil {
				t.Fatal(err)
			}

			ref, err = repo.Reference(plumbing.ReferenceName(refName), true)
			if err != nil {
				t.Fatal(err)
			}
		} else {
			t.Fatal(err)
		}
	}

	commit := &object.Commit{
		TreeHash: treeID,
		Author: object.Signature{
			When: when,
		},
	}
	if !ref.Hash().IsZero() {
		commit.ParentHashes = []plumbing.Hash{ref.Hash()}
	}

	obj := repo.Storer.NewEncodedObject()
	if err := commit.Encode(obj); err != nil {
		t.Fatal(err)
	}

	commitID, err := repo.Storer.SetEncodedObject(obj)
	if err != nil {
		t.Fatal(err)
	}

	newRef := plumbing.NewHashReference(plumbing.ReferenceName(refName), commitID)
	if err := repo.Storer.CheckAndSetReference(newRef, ref); err != nil {
		t.Fatal(err)
	}

	return commitID
}

// A remote is free to advertise a name go-git will not store. Dropping it
// where the advertisement becomes a list is what keeps one such name from
// costing the whole fetch, and mirrors filter_refs in fetch-pack.c.
func (s *RemoteSuite) TestReferenceStorageFromRefsDropsUnusableNames() {
	hash := plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5")
	refs := make([]*plumbing.Reference, 0, 8)
	for _, n := range []plumbing.ReferenceName{
		"HEAD",
		"refs/heads/main",
		"refs/heads/@",
		"refs/heads/-foo",
		"refs/heads/stale.lock",
		"refs/heads/bad~name",
		"refs/heads/.hidden",
		"refs/heads/a..b",
	} {
		refs = append(refs, plumbing.NewHashReference(n, hash))
	}

	got := referenceStorageFromRefs(refs, true)

	for _, n := range []plumbing.ReferenceName{"HEAD", "refs/heads/main", "refs/heads/@", "refs/heads/-foo"} {
		_, err := got.Reference(n)
		s.NoError(err, "%q must survive", n)
	}
	for _, n := range []plumbing.ReferenceName{
		"refs/heads/stale.lock", "refs/heads/bad~name",
		"refs/heads/.hidden", "refs/heads/a..b",
	} {
		_, err := got.Reference(n)
		s.ErrorIs(err, plumbing.ErrReferenceNotFound, "%q must be dropped", n)
	}
}

// A refspec names a destination the remote did not choose, so the storer can
// refuse one even after the advertisement has been filtered. That must cost
// the single reference and not the fetch, which is what git does in
// get_fetch_map. Asserted through a real fetch rather than through the
// predicate, because the predicate was never the part that broke.
func (s *RemoteSuite) TestFetchSkipsUnstorableDestination() {
	const traceMode = "GO_GIT_TEST_FETCH_TRACE"
	mode := os.Getenv(traceMode)
	if mode == "" {
		// Trace configuration is process-wide, so each mode runs in isolation
		// from the other parallel repository suites.
		executable, err := os.Executable()
		s.Require().NoError(err)
		for _, mode := range []string{"enabled", "disabled"} {
			s.Run(mode, func() {
				cmd := exec.Command(executable, "-test.v", "-test.run=^TestRemoteSuite$/^TestFetchSkipsUnstorableDestination$")
				cmd.Env = append(os.Environ(), traceMode+"="+mode)
				output, err := cmd.CombinedOutput()
				s.Require().NoError(err, "%s", output)
				s.Contains(string(output), "--- PASS: TestRemoteSuite/TestFetchSkipsUnstorableDestination (")
			})
		}
		return
	}

	var diagnostic bytes.Buffer
	trace.SetLogger(log.New(&diagnostic, "", 0))
	if mode == "enabled" {
		trace.SetTarget(trace.General)
	} else {
		trace.SetTarget(0)
	}

	url := s.GetBasicLocalRepositoryURL()
	// A filesystem storer, because the name gate this exercises is the dotgit
	// one; memory storage accepts any name.
	dir := s.T().TempDir()
	st := filesystem.NewStorage(osfs.New(dir), cache.NewObjectLRUDefault())
	r := NewRemote(st, &config.RemoteConfig{
		Name: DefaultRemoteName,
		URLs: []string{url},
	})

	err := r.Fetch(&FetchOptions{RefSpecs: []config.RefSpec{
		// Refused by the format rules, and by the dot-fold rule that only
		// the storer applies. Both must be skipped, not fatal.
		"+refs/heads/master:refs/heads/broken.lock",
		"+refs/heads/master:refs/heads/nz/\u200c./sub",
		"+refs/heads/master:refs/heads/good",
	}})
	s.Require().NoError(err)

	_, err = r.s.Reference("refs/heads/good")
	s.NoError(err, "the usable destination must be stored")

	// Checked on disk rather than through Reference, which gates the same
	// names and would report an error either way.
	for _, p := range []string{"refs/heads/broken.lock", "refs/heads/nz/\u200c./sub"} {
		_, err := os.Stat(filepath.Join(dir, filepath.FromSlash(p)))
		s.True(os.IsNotExist(err), "%q must not have become a path", p)
	}

	if mode == "enabled" {
		for _, name := range []string{"refs/heads/broken.lock", "refs/heads/nz/\u200c./sub"} {
			err := st.SetReference(plumbing.NewHashReference(plumbing.ReferenceName(name), plumbing.ZeroHash))
			s.Require().ErrorIs(err, plumbing.ErrInvalidReferenceName)
			s.Contains(diagnostic.String(), fmt.Sprintf("ignoring local ref %q from remote ref %q: %q\n",
				name, "refs/heads/master", err.Error()))
		}
	} else {
		s.Empty(diagnostic.String())
	}
}

func (s *RemoteSuite) TestCloneAndFetchSkipUnstorableTags() {
	srcFS, err := fixtures.Basic().One().DotGit(fixtures.WithTargetDir(s.T().TempDir))
	s.Require().NoError(err)
	src := filesystem.NewStorage(srcFS, cache.NewObjectLRUDefault())
	defer func() { s.Require().NoError(src.Close()) }()
	head, err := src.Reference(plumbing.Master)
	s.Require().NoError(err)
	validTag := plumbing.ReferenceName("refs/tags/valid-name")
	invalidTag := plumbing.ReferenceName("refs/tags/nz/\u200c./tag")
	for _, name := range []plumbing.ReferenceName{validTag, invalidTag} {
		s.Require().NoError(util.WriteFile(srcFS, name.String(), []byte(head.Hash().String()+"\n"), 0o644))
	}

	for _, operation := range []string{"clone", "fetch"} {
		for _, mode := range []struct {
			name string
			tags plumbing.TagMode
		}{{"default", plumbing.InvalidTagMode}, {"all", plumbing.AllTags}, {"none", plumbing.NoTags}} {
			s.Run(operation+"/"+mode.name, func() {
				var dst *Repository
				var err error
				branch := plumbing.Master
				if operation == "clone" {
					dst, err = PlainClone(s.T().TempDir(), &CloneOptions{URL: srcFS.Root(), Bare: true, Tags: mode.tags})
				} else {
					dst, err = PlainInit(s.T().TempDir(), true)
					s.Require().NoError(err)
					remote := NewRemote(dst.Storer, &config.RemoteConfig{Name: DefaultRemoteName, URLs: []string{srcFS.Root()}})
					err = remote.Fetch(&FetchOptions{Tags: mode.tags, RefSpecs: []config.RefSpec{"+refs/heads/*:refs/remotes/origin/*"}})
					branch = plumbing.NewRemoteReferenceName(DefaultRemoteName, "master")
				}
				s.Require().NoError(err)
				defer func() { s.Require().NoError(dst.Close()) }()
				ref, err := dst.Storer.Reference(branch)
				s.Require().NoError(err)
				s.Require().Equal(head.Hash(), ref.Hash())
				ref, err = dst.Storer.Reference(validTag)
				if mode.tags == plumbing.NoTags {
					s.Require().ErrorIs(err, plumbing.ErrReferenceNotFound)
				} else {
					s.Require().NoError(err)
					s.Require().Equal(head.Hash(), ref.Hash())
				}
				iter, err := dst.References()
				s.Require().NoError(err)
				s.Require().NoError(iter.ForEach(func(ref *plumbing.Reference) error {
					s.Require().NotEqual(invalidTag, ref.Name())
					return nil
				}))
			})
		}
	}
}

type tagRefErrorStorage struct {
	storage.Storer
	name                        plumbing.ReferenceName
	readErr, writeErr           error
	readFailures, writeFailures int
}

func (s *tagRefErrorStorage) Reference(name plumbing.ReferenceName) (*plumbing.Reference, error) {
	if name == s.name && s.readErr != nil {
		s.readFailures++
		return nil, s.readErr
	}
	return s.Storer.Reference(name)
}

func (s *tagRefErrorStorage) CheckAndSetReference(ref, old *plumbing.Reference) error {
	if ref.Name() == s.name && s.writeErr != nil {
		s.writeFailures++
		return s.writeErr
	}
	return s.Storer.CheckAndSetReference(ref, old)
}

func (s *RemoteSuite) TestFetchTagStorageErrors() {
	srcFS, err := fixtures.Basic().One().DotGit(fixtures.WithTargetDir(s.T().TempDir))
	s.Require().NoError(err)
	src := filesystem.NewStorage(srcFS, cache.NewObjectLRUDefault())
	defer func() { s.Require().NoError(src.Close()) }()
	head, err := src.Reference(plumbing.Master)
	s.Require().NoError(err)
	target := plumbing.ReferenceName("refs/tags/rejected")
	validTag := plumbing.ReferenceName("refs/tags/allowed")
	for _, name := range []plumbing.ReferenceName{target, validTag} {
		s.Require().NoError(src.SetReference(plumbing.NewHashReference(name, head.Hash())))
	}

	for _, phase := range []string{"read", "write"} {
		for _, rejectedName := range []bool{false, true} {
			s.Run(fmt.Sprintf("%s/name-error=%t", phase, rejectedName), func() {
				cause := errors.New("reference storage unavailable")
				if rejectedName {
					cause = plumbing.ErrInvalidReferenceName
				}
				dst := memory.NewStorage()
				st := &tagRefErrorStorage{Storer: dst, name: target}
				if phase == "read" {
					st.readErr = fmt.Errorf("reading tag: %w", cause)
				} else {
					st.writeErr = fmt.Errorf("writing tag: %w", cause)
				}
				remote := NewRemote(st, &config.RemoteConfig{Name: DefaultRemoteName, URLs: []string{srcFS.Root()}})
				err := remote.Fetch(&FetchOptions{RefSpecs: []config.RefSpec{"+refs/heads/*:refs/remotes/origin/*"}})
				if rejectedName {
					s.Require().NoError(err)
					ref, err := dst.Reference(validTag)
					s.Require().NoError(err)
					s.Require().Equal(head.Hash(), ref.Hash())
				} else {
					s.Require().ErrorIs(err, cause)
				}
				_, err = dst.Reference(target)
				s.Require().ErrorIs(err, plumbing.ErrReferenceNotFound)
				ref, err := dst.Reference(plumbing.NewRemoteReferenceName(DefaultRemoteName, "master"))
				s.Require().NoError(err)
				s.Require().Equal(head.Hash(), ref.Hash())
				if phase == "read" {
					s.Require().Positive(st.readFailures)
					s.Require().Zero(st.writeFailures)
				} else {
					s.Require().Zero(st.readFailures)
					s.Require().Positive(st.writeFailures)
				}
			})
		}
	}
}

func (s *RemoteSuite) TestPushRejectsMalformedWildcardSourcesBeforePrune() {
	for _, tc := range []struct {
		spec   config.RefSpec
		source string
	}{
		{"refs/heads/*.lock:refs/heads/*", "refs/heads/keep.lock"},
		{"refs/heads/.*:refs/heads/*", "refs/heads/.keep"},
		{"refs/heads/a..*:refs/heads/*", "refs/heads/a..keep"},
		{"*.lock:refs/heads/*", "keep.lock"},
	} {
		s.Run(tc.spec.String(), func() {
			srcFS, err := fixtures.Basic().One().DotGit(fixtures.WithTargetDir(s.T().TempDir))
			s.Require().NoError(err)
			src := filesystem.NewStorage(srcFS, cache.NewObjectLRUDefault())
			defer func() { s.Require().NoError(src.Close()) }()
			head, err := src.Reference(plumbing.Master)
			s.Require().NoError(err)
			dir := s.T().TempDir()
			dst, err := PlainClone(dir, &CloneOptions{URL: srcFS.Root(), Bare: true})
			s.Require().NoError(err)
			defer func() { s.Require().NoError(dst.Close()) }()
			keep := plumbing.NewHashReference("refs/heads/keep", head.Hash())
			s.Require().NoError(dst.Storer.SetReference(keep))
			s.Require().NoError(util.WriteFile(srcFS, tc.source, []byte(head.Hash().String()+"\n"), 0o644))
			remote := NewRemote(src, &config.RemoteConfig{Name: DefaultRemoteName, URLs: []string{dir}})
			err = remote.Push(&PushOptions{Prune: true, RefSpecs: []config.RefSpec{
				"refs/heads/master:refs/heads/allowed", tc.spec,
			}})
			s.Require().ErrorIs(err, plumbing.ErrInvalidReferenceName)
			ref, err := dst.Storer.Reference(keep.Name())
			s.Require().NoError(err)
			s.Require().Equal(keep, ref)
			_, err = dst.Storer.Reference("refs/heads/allowed")
			s.Require().ErrorIs(err, plumbing.ErrReferenceNotFound)
		})
	}
}

func (s *RemoteSuite) TestPushPreservesValidWildcardSources() {
	for _, tc := range []struct {
		spec                config.RefSpec
		source, destination plumbing.ReferenceName
	}{
		{"refs/heads/*/topic:refs/heads/*", "refs/heads/feature/topic", "refs/heads/feature"},
		{"*:refs/backup/*", "refs/heads/master", "refs/backup/refs/heads/master"},
		{"refs/heads/-*:refs/heads/kept-*", "refs/heads/-foo", "refs/heads/kept-foo"},
		{"refs/heads/@*:refs/heads/kept-*", "refs/heads/@", "refs/heads/kept-"},
		{"refs/heads/*lock:refs/heads/kept-*", "refs/heads/clock", "refs/heads/kept-c"},
	} {
		s.Run(tc.spec.String(), func() {
			srcFS, err := fixtures.Basic().One().DotGit(fixtures.WithMemFS())
			s.Require().NoError(err)
			src := filesystem.NewStorage(srcFS, cache.NewObjectLRUDefault())
			defer func() { s.Require().NoError(src.Close()) }()
			head, err := src.Reference(plumbing.Master)
			s.Require().NoError(err)
			s.Require().NoError(src.SetReference(plumbing.NewHashReference(tc.source, head.Hash())))
			dir := s.T().TempDir()
			dst, err := PlainInit(dir, true)
			s.Require().NoError(err)
			defer func() { s.Require().NoError(dst.Close()) }()
			remote := NewRemote(src, &config.RemoteConfig{Name: DefaultRemoteName, URLs: []string{dir}})
			s.Require().NoError(remote.Push(&PushOptions{RefSpecs: []config.RefSpec{tc.spec}}))
			ref, err := dst.Storer.Reference(tc.destination)
			s.Require().NoError(err)
			s.Require().Equal(head.Hash(), ref.Hash())
		})
	}
}

func TestForcedDeleteBuildsCommand(t *testing.T) {
	t.Parallel()
	for _, spec := range []config.RefSpec{":refs/heads/victim", "+:refs/heads/victim"} {
		t.Run(spec.String(), func(t *testing.T) {
			t.Parallel()
			local := memory.NewStorage()
			remote := memory.NewStorage()
			name := plumbing.NewBranchReferenceName("victim")
			hash := plumbing.NewHash("1111111111111111111111111111111111111111")
			if err := remote.SetReference(plumbing.NewHashReference(name, hash)); err != nil {
				t.Fatal(err)
			}
			r := NewRemote(local, &config.RemoteConfig{Name: "origin"})
			var cmds []*packp.Command
			if err := r.addReferencesToUpdate([]config.RefSpec{spec}, nil, remote, &cmds, false, nil); err != nil {
				t.Fatal(err)
			}
			if len(cmds) != 1 {
				t.Fatalf("deletion commands = %d, want 1", len(cmds))
			}
			if cmds[0].Name != name || cmds[0].Old != hash || !cmds[0].New.IsZero() {
				t.Fatalf("unexpected deletion command: %+v", cmds[0])
			}
		})
	}
}

func TestFetchShallowSHA256(t *testing.T) {
	t.Parallel()

	for _, v := range []protocol.Version{protocol.V1, protocol.V2} {
		t.Run(v.String(), func(t *testing.T) {
			t.Parallel()

			remoteURL := t.TempDir()
			remote, err := PlainInit(remoteURL, false, WithObjectFormat(formatcfg.SHA256))
			require.NoError(t, err)
			_ = CommitNewFile(t, remote, "File1")
			head := CommitNewFile(t, remote, "File2")

			repo, err := PlainInit(t.TempDir(), false, WithObjectFormat(formatcfg.SHA256))
			require.NoError(t, err)
			cfg, err := repo.Config()
			require.NoError(t, err)
			cfg.Protocol.Version = v
			require.NoError(t, repo.SetConfig(cfg))
			_, err = repo.CreateRemote(&config.RemoteConfig{Name: DefaultRemoteName, URLs: []string{remoteURL}})
			require.NoError(t, err)

			// A decode error in the v1 negotiation deadlocks the in-process
			// transport, and cancelling the context does not end it, so
			// bound the wait here rather than hang until the test binary
			// times out.
			done := make(chan error, 1)
			go func() { done <- repo.Fetch(&FetchOptions{Depth: 1}) }()
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(time.Minute):
				t.Fatal("shallow fetch did not complete")
			}

			shallows, err := repo.Storer.Shallow()
			require.NoError(t, err)
			require.Equal(t, []plumbing.Hash{head}, shallows)
		})
	}
}

// Push commands must spell the zero id in the repository's object format.
// Git's receive-pack on a sha256 repository rejects a 40-hex zero id with
// "protocol error: expected old/new/ref".
func TestPushCommandsUseZeroIDOfObjectFormat(t *testing.T) {
	t.Parallel()

	repo, err := Init(memory.NewStorage(memory.WithObjectFormat(formatcfg.SHA256)),
		WithWorkTree(memfs.New()), WithObjectFormat(formatcfg.SHA256))
	require.NoError(t, err)
	wt, err := repo.Worktree()
	require.NoError(t, err)
	sig := &object.Signature{Name: "a", Email: "a@example.com", When: time.Unix(0, 0)}
	commit, err := wt.Commit("c", &CommitOptions{Author: sig, Committer: sig, AllowEmptyCommits: true})
	require.NoError(t, err)
	tag, err := repo.CreateTag("v1", commit, &CreateTagOptions{Tagger: sig, Message: "v1"})
	require.NoError(t, err)

	localRefs := []*plumbing.Reference{
		plumbing.NewHashReference("refs/heads/master", commit),
		tag,
	}
	remoteRefs := memory.NewStorage(memory.WithObjectFormat(formatcfg.SHA256))
	require.NoError(t, remoteRefs.SetReference(plumbing.NewHashReference("refs/heads/gone", commit)))

	r := NewRemote(repo.Storer, &config.RemoteConfig{Name: DefaultRemoteName, URLs: []string{"file:///unused"}})
	var cmds []*packp.Command
	refspecs := []config.RefSpec{
		"refs/heads/master:refs/heads/master",
		config.RefSpec(commit.String() + ":refs/heads/by-id"),
	}
	require.NoError(t, r.addReferencesToUpdate(refspecs, localRefs, remoteRefs, &cmds, false, nil))
	require.NoError(t, r.addReachableTags(localRefs, remoteRefs, &cmds))
	deletes := []config.RefSpec{":refs/heads/gone"}
	require.NoError(t, r.addReferencesToUpdate(deletes, localRefs, remoteRefs, &cmds, false, nil))

	zero := plumbing.ZeroID(formatcfg.SHA256)
	got := map[plumbing.ReferenceName]*packp.Command{}
	for _, cmd := range cmds {
		got[cmd.Name] = cmd
	}
	require.Len(t, got, 4)
	assert.Equal(t, zero, got["refs/heads/master"].Old)
	assert.Equal(t, zero, got["refs/heads/by-id"].Old)
	assert.Equal(t, zero, got["refs/tags/v1"].Old)
	assert.Equal(t, zero, got["refs/heads/gone"].New)
}

func TestPushSHA256ToFileRemote(t *testing.T) {
	t.Parallel()

	remotePath := t.TempDir()
	_, err := PlainInit(remotePath, true, WithObjectFormat(formatcfg.SHA256))
	require.NoError(t, err)

	repo, err := Init(memory.NewStorage(memory.WithObjectFormat(formatcfg.SHA256)),
		WithWorkTree(memfs.New()), WithObjectFormat(formatcfg.SHA256))
	require.NoError(t, err)
	_, err = repo.CreateRemote(&config.RemoteConfig{Name: DefaultRemoteName, URLs: []string{"file://" + remotePath}})
	require.NoError(t, err)

	wt, err := repo.Worktree()
	require.NoError(t, err)
	sig := &object.Signature{Name: "a", Email: "a@example.com", When: time.Unix(0, 0)}
	refspecs := []config.RefSpec{"refs/heads/master:refs/heads/master"}

	// The first push goes to an empty remote, whose advertisement carries
	// only the capabilities^{} line. The second updates an existing ref.
	for range 2 {
		commit, err := wt.Commit("c", &CommitOptions{Author: sig, Committer: sig, AllowEmptyCommits: true})
		require.NoError(t, err)
		require.NoError(t, repo.Push(&PushOptions{RefSpecs: refspecs}))

		remote, err := PlainOpen(remotePath)
		require.NoError(t, err)
		ref, err := remote.Reference("refs/heads/master", false)
		require.NoError(t, err)
		assert.Equal(t, commit, ref.Hash())
	}
}
