package transport

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	fixtures "github.com/go-git/go-git-fixtures/v6"
	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/cache"
	formatcfg "github.com/go-git/go-git/v6/plumbing/format/config"
	"github.com/go-git/go-git/v6/plumbing/format/pktline"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/plumbing/storer"
	"github.com/go-git/go-git/v6/storage"
	"github.com/go-git/go-git/v6/storage/filesystem"
	"github.com/go-git/go-git/v6/storage/memory"
	"github.com/go-git/go-git/v6/utils/ioutil"
)

func basicV2Storage(t testing.TB) storage.Storer {
	t.Helper()
	return v2StorageFromFixture(t, fixtures.Basic().One())
}

func v2StorageFromFixture(t testing.TB, f *fixtures.Fixture) storage.Storer {
	t.Helper()
	dot, err := f.DotGit(fixtures.WithTargetDir(t.TempDir))
	require.NoError(t, err)
	st := filesystem.NewStorage(dot, cache.NewObjectLRUDefault())
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// v2Request encodes a protocol-v2 command request: command line, optional
// header lines, a delim packet, the post-delim argument lines, and a flush.
func v2Request(t testing.TB, command string, headers, args []string) io.ReadCloser {
	t.Helper()
	var buf bytes.Buffer
	_, err := pktline.Writef(&buf, "command=%s\n", command)
	require.NoError(t, err)
	for _, h := range headers {
		_, err := pktline.Writef(&buf, "%s\n", h)
		require.NoError(t, err)
	}
	require.NoError(t, pktline.WriteDelim(&buf))
	for _, a := range args {
		_, err := pktline.Writef(&buf, "%s\n", a)
		require.NoError(t, err)
	}
	require.NoError(t, pktline.WriteFlush(&buf))
	return io.NopCloser(&buf)
}

func serveUploadPackV2Test(t testing.TB, st storage.Storer, r io.ReadCloser) string {
	t.Helper()
	var out bytes.Buffer
	err := UploadPack(context.TODO(), st, r, ioutil.WriteNopCloser(&out), &UploadPackRequest{
		GitProtocol:  "version=2",
		StatelessRPC: true,
	})
	require.NoError(t, err)
	return out.String()
}

func TestUploadPackV2AdvertisementCapabilities(t *testing.T) {
	t.Parallel()
	st := basicV2Storage(t)

	var out bytes.Buffer
	err := UploadPack(context.TODO(), st, io.NopCloser(bytes.NewBuffer(nil)), ioutil.WriteNopCloser(&out), &UploadPackRequest{
		GitProtocol:   "version=2",
		AdvertiseRefs: true,
		StatelessRPC:  true,
	})
	require.NoError(t, err)
	adv := out.String()

	require.Contains(t, adv, "version 2")
	require.Contains(t, adv, "ls-refs")
	require.Contains(t, adv, "fetch=shallow")
	require.Contains(t, adv, "object-format=")

	// git omits the smart-HTTP "# service=..." line for v2 even over HTTP
	// (http-backend.c get_info_refs): the response starts with the version
	// packet. Emitting it would diverge from the reference server.
	require.NotContains(t, adv, "# service=")
	require.True(t, strings.HasPrefix(adv[4:], "version 2"),
		"v2 advertisement must start with the version packet, got %q", adv[:32])

	// Capabilities the server does not implement must not be advertised,
	// otherwise clients request features that are silently dropped or
	// produce malformed responses.
	require.NotContains(t, adv, "wait-for-done")
	require.NotContains(t, adv, "unborn")
	require.NotContains(t, adv, "server-option")
}

func TestUploadPackV2LsRefsPeeledInline(t *testing.T) {
	t.Parallel()
	st := v2StorageFromFixture(t, fixtures.ByTag("tags").One())

	out := serveUploadPackV2Test(t, st, v2Request(t, "ls-refs", nil, []string{"peel"}))

	// Protocol v2 ls-refs encodes the peeled value as a same-line attribute
	// "peeled:<oid>", not as a separate "<oid> <name>^{}" line (the v0/v1
	// advertisement format).
	require.Contains(t, out, "peeled:")
	require.NotContains(t, out, "^{}")
}

func TestUploadPackV2FetchShallowDeepen(t *testing.T) {
	t.Parallel()
	st := basicV2Storage(t)
	head, err := storer.ResolveReference(st, plumbing.HEAD)
	require.NoError(t, err)

	// A depth-1 fetch: the tip is the shallow boundary. The response carries a
	// shallow-info section (shallow <tip>) before the packfile.
	out := serveUploadPackV2Test(t, st, v2Request(t, "fetch", nil, []string{
		"want " + head.Hash().String(),
		"deepen 1",
		"done",
	}))

	require.Contains(t, out, "shallow-info")
	require.Contains(t, out, "shallow "+head.Hash().String())
	require.Contains(t, out, "packfile")
	require.Less(t, strings.Index(out, "shallow-info"), strings.Index(out, "packfile"),
		"shallow-info must precede the packfile section")
}

func TestUploadPackV2FetchNoDeepenNoShallowInfo(t *testing.T) {
	t.Parallel()
	st := basicV2Storage(t)
	head, err := storer.ResolveReference(st, plumbing.HEAD)
	require.NoError(t, err)

	out := serveUploadPackV2Test(t, st, v2Request(t, "fetch", nil, []string{
		"want " + head.Hash().String(),
		"done",
	}))

	require.NotContains(t, out, "shallow-info")
	require.Contains(t, out, "packfile")
}

func TestUploadPackV2FetchFromShallowServer(t *testing.T) {
	t.Parallel()
	st := basicV2Storage(t)
	head, err := storer.ResolveReference(st, plumbing.HEAD)
	require.NoError(t, err)
	commit, err := object.GetCommit(st, head.Hash())
	require.NoError(t, err)
	require.NotEmpty(t, commit.ParentHashes)
	shallow := commit.ParentHashes[0]
	require.NoError(t, st.SetShallow([]plumbing.Hash{shallow}))

	out := serveUploadPackV2Test(t, st, v2Request(t, "fetch", nil, []string{
		"want " + head.Hash().String(),
		"done",
	}))

	metadata, _, hasPackfile := strings.Cut(out, "packfile")
	require.True(t, hasPackfile)
	require.Contains(t, metadata, "shallow-info")
	require.Contains(t, metadata, "shallow "+shallow.String())
	require.Contains(t, out, "packfile")
}

func TestUploadPackV2FetchFromShallowServerWithUnreachableBoundary(t *testing.T) {
	t.Parallel()
	st := basicV2Storage(t)
	head, err := storer.ResolveReference(st, plumbing.HEAD)
	require.NoError(t, err)
	headCommit, err := object.GetCommit(st, head.Hash())
	require.NoError(t, err)
	branch, err := storer.ResolveReference(st, plumbing.NewBranchReferenceName("branch"))
	require.NoError(t, err)
	branchCommit, err := object.GetCommit(st, branch.Hash())
	require.NoError(t, err)
	require.NotEqual(t, head.Hash(), branch.Hash())
	require.Equal(t, headCommit.ParentHashes, branchCommit.ParentHashes)
	shallow := branch.Hash()
	require.NoError(t, st.SetShallow([]plumbing.Hash{shallow}))

	for _, tc := range []struct {
		name         string
		deepen       string
		wantBoundary bool
	}{
		{name: "unbounded fetch omits unreachable server shallow boundary"},
		{name: "depth fetch keeps an empty shallow-info section when boundary is unreachable", deepen: "deepen 5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			args := []string{"want " + head.Hash().String()}
			if tc.deepen != "" {
				args = append(args, tc.deepen)
			}
			args = append(args, "done")
			out := serveUploadPackV2Test(t, st, v2Request(t, "fetch", nil, args))

			metadata, _, hasPackfile := strings.Cut(out, "packfile")
			require.True(t, hasPackfile)
			require.Contains(t, metadata, "shallow-info")
			if tc.wantBoundary {
				require.Contains(t, metadata, "shallow "+shallow.String())
			} else {
				require.NotContains(t, metadata, "shallow "+shallow.String())
			}
		})
	}
}

func TestUploadPackV2FetchDeepenStopsAtShallowServerBoundary(t *testing.T) {
	t.Parallel()
	testUploadPackV2FetchStopsAtShallowServerBoundary(t, "deepen 5")
}

func TestUploadPackV2FetchDeepenSinceStopsAtShallowServerBoundary(t *testing.T) {
	t.Parallel()
	testUploadPackV2FetchStopsAtShallowServerBoundary(t, "deepen-since 0")
}

func testUploadPackV2FetchStopsAtShallowServerBoundary(t *testing.T, deepen string) {
	t.Helper()
	st := basicV2Storage(t)
	head, err := storer.ResolveReference(st, plumbing.HEAD)
	require.NoError(t, err)
	commit, err := object.GetCommit(st, head.Hash())
	require.NoError(t, err)
	require.NotEmpty(t, commit.ParentHashes)
	shallow := commit.ParentHashes[0]
	require.NoError(t, st.SetShallow([]plumbing.Hash{shallow}))

	out := serveUploadPackV2Test(t, st, v2Request(t, "fetch", nil, []string{
		"want " + head.Hash().String(),
		deepen,
		"done",
	}))

	metadata, _, hasPackfile := strings.Cut(out, "packfile")
	require.True(t, hasPackfile)
	require.Contains(t, metadata, "shallow-info")
	require.Contains(t, metadata, "shallow "+shallow.String())
	require.NotContains(t, metadata, "shallow "+head.Hash().String())
	require.Contains(t, out, "packfile")
}

func TestUploadPackV2FetchCloneNoHaves(t *testing.T) {
	t.Parallel()
	st := basicV2Storage(t)
	head, err := storer.ResolveReference(st, plumbing.HEAD)
	require.NoError(t, err)

	out := serveUploadPackV2Test(t, st, v2Request(t, "fetch", nil, []string{
		"want " + head.Hash().String(),
		"done",
	}))

	// No haves: clone-like, no acknowledgments section, packfile follows.
	require.NotContains(t, out, "acknowledgments")
	require.Contains(t, out, "packfile")
}

func TestUploadPackV2FetchReadyWithCommonHave(t *testing.T) {
	t.Parallel()
	st := basicV2Storage(t)
	head, err := storer.ResolveReference(st, plumbing.HEAD)
	require.NoError(t, err)

	out := serveUploadPackV2Test(t, st, v2Request(t, "fetch", nil, []string{
		"want " + head.Hash().String(),
		"have " + head.Hash().String(),
	}))

	// A common object is known: acknowledgments section with ACK + ready,
	// then the packfile. ready must precede packfile.
	require.Contains(t, out, "acknowledgments")
	require.Contains(t, out, "ACK "+head.Hash().String())
	require.Contains(t, out, "ready")
	require.Contains(t, out, "packfile")
	require.Less(t, strings.Index(out, "ready"), strings.Index(out, "packfile"),
		"ready must be emitted before the packfile section")
}

func TestUploadPackV2FetchCommonButNotReady(t *testing.T) {
	t.Parallel()
	r := mergeHistory(t)
	r.commit("Z")

	// Z is known, so it is ACK'd, but it shares no history with the want: no
	// want reaches a common commit, so the server withholds "ready" and ends
	// with a flush (no packfile), mirroring upstream ok_to_give_up.
	out := serveUploadPackV2Test(t, r.st, v2Request(t, "fetch", nil, []string{
		"want " + r.commits["Y"].String(),
		"have " + r.commits["Z"].String(),
	}))

	require.Contains(t, out, "ACK "+r.commits["Z"].String())
	require.NotContains(t, out, "ready")
	require.NotContains(t, out, "packfile")
}

func TestUploadPackV2FetchAcknowledgesOnlyHavesNotImpliedByEarlierOnes(t *testing.T) {
	t.Parallel()
	r := mergeHistory(t)

	out := serveUploadPackV2Test(t, r.st, v2Request(t, "fetch", nil, []string{
		"want " + r.commits["D"].String(),
		"have " + r.commits["C"].String(),
		"have " + r.commits["C"].String(),
		"have " + r.commits["B"].String(),
	}))

	require.Equal(t, 1, strings.Count(out, "ACK "+r.commits["C"].String()))
	require.NotContains(t, out, "ACK "+r.commits["B"].String())
	require.Contains(t, out, "ready")
}

func TestUploadPackV2FetchReadyWhenHaveIsChildOfWant(t *testing.T) {
	t.Parallel()
	r := mergeHistory(t)

	// A client that has D has its parent M, so a want of M is anchored and the
	// server is ready (upstream marks the parents of common commits).
	out := serveUploadPackV2Test(t, r.st, v2Request(t, "fetch", nil, []string{
		"want " + r.commits["M"].String(),
		"have " + r.commits["D"].String(),
	}))

	require.Contains(t, out, "ACK "+r.commits["D"].String())
	require.Contains(t, out, "ready")
	require.Contains(t, out, "packfile")
}

func TestUploadPackV2FetchNoWantsEmitsNothing(t *testing.T) {
	t.Parallel()
	st := basicV2Storage(t)

	// No want lines: upstream emits no response at all (no stray flush).
	out := serveUploadPackV2Test(t, st, v2Request(t, "fetch", nil, []string{"have " + plumbing.ZeroHash.String()}))
	require.Empty(t, out)
}

// fetch=filter is not advertised, so a filter argument is refused, as
// upload-pack refuses it with uploadpack.allowFilter unset. So is any
// argument the server does not know, and nothing before the flush-pkt
// may end the arguments early and hide one.
func TestUploadPackV2FetchRejectsUnadvertisedArgs(t *testing.T) {
	t.Parallel()
	st := basicV2Storage(t)
	head, err := storer.ResolveReference(st, plumbing.HEAD)
	require.NoError(t, err)
	want := "want " + head.Hash().String()

	for _, tc := range []struct {
		name string
		args []string // "<delim>" writes a delim-pkt
		err  error
		msg  string
	}{
		{name: "filter", args: []string{want, "filter blob:none", "done"}, err: ErrFilterNotSupported},
		{name: "unknown argument", args: []string{want, "sideband-all", "done"}, msg: "unexpected line"},
		{name: "filter after empty line", args: []string{want, "done", "", "filter blob:none"}, msg: "unexpected line"},
		{name: "filter after delim-pkt", args: []string{want, "done", "<delim>", "filter blob:none"}, msg: "expected flush"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var req bytes.Buffer
			_, err := pktline.WriteString(&req, "command=fetch\n")
			require.NoError(t, err)
			require.NoError(t, pktline.WriteDelim(&req))
			for _, a := range tc.args {
				if a == "<delim>" {
					require.NoError(t, pktline.WriteDelim(&req))
					continue
				}
				_, err := pktline.Writef(&req, "%s\n", a)
				require.NoError(t, err)
			}
			require.NoError(t, pktline.WriteFlush(&req))

			var out bytes.Buffer
			err = UploadPack(context.TODO(), st, io.NopCloser(&req), ioutil.WriteNopCloser(&out), &UploadPackRequest{
				GitProtocol:  "version=2",
				StatelessRPC: true,
			})
			if tc.err != nil {
				require.ErrorIs(t, err, tc.err)
			} else {
				require.ErrorContains(t, err, tc.msg)
			}
			require.Empty(t, out.String(), "a refused request must not be answered")
		})
	}
}

func TestUploadPackV2LsRefsHeadResolvedOID(t *testing.T) {
	t.Parallel()
	st := basicV2Storage(t)

	head, err := storer.ResolveReference(st, plumbing.HEAD)
	require.NoError(t, err)

	out := serveUploadPackV2Test(t, st, v2Request(t, "ls-refs", nil, []string{"symrefs"}))

	// Upstream send_ref emits HEAD with its resolved object id and a
	// symref-target attribute, not a zero id. This is why the server encodes
	// ls-refs lines directly rather than through packp.LsRefsOutput, whose
	// symbolic references cannot carry a resolved hash.
	require.Contains(t, out, head.Hash().String()+" HEAD symref-target:"+head.Name().String())
	require.NotContains(t, out, plumbing.ZeroHash.String()+" HEAD")
}

func TestUploadPackV2LsRefsHeadFilteredByPrefix(t *testing.T) {
	t.Parallel()
	st := basicV2Storage(t)

	// With a ref-prefix that excludes HEAD, upstream does not advertise HEAD
	// (send_ref applies ref_match to HEAD too). No ref ending in HEAD matches
	// "refs/heads/", so none should appear.
	out := serveUploadPackV2Test(t, st, v2Request(t, "ls-refs", nil, []string{"ref-prefix refs/heads/"}))

	require.Contains(t, out, "refs/heads/master")
	require.NotContains(t, out, "HEAD")
}

func TestUploadPackV2FetchNotReadyContinuesNegotiation(t *testing.T) {
	t.Parallel()
	st := basicV2Storage(t)
	head, err := storer.ResolveReference(st, plumbing.HEAD)
	require.NoError(t, err)

	// A have the server does not know about: no common base yet, so the
	// server must NAK and end the acknowledgments section with a flush,
	// without sending a packfile. Negotiation continues in a later request.
	unknown := "1111111111111111111111111111111111111111"
	out := serveUploadPackV2Test(t, st, v2Request(t, "fetch", nil, []string{
		"want " + head.Hash().String(),
		"have " + unknown,
	}))

	require.Contains(t, out, "acknowledgments")
	require.Contains(t, out, "NAK")
	require.NotContains(t, out, "ready")
	require.NotContains(t, out, "packfile")
}

func TestUploadPackV2ObjectFormat(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		repoFormat formatcfg.ObjectFormat
		headers    []string
		wantErr    string
	}{
		{name: "sha256 repository accepts sha256 client", repoFormat: formatcfg.SHA256, headers: []string{"object-format=sha256"}},
		{name: "sha1 repository accepts client without object-format", repoFormat: formatcfg.SHA1},
		{name: "last of several object-format lines is used", repoFormat: formatcfg.SHA256, headers: []string{"object-format=sha1", "object-format=sha256"}},
		{name: "sha256 repository refuses client without object-format", repoFormat: formatcfg.SHA256, wantErr: `client "sha1", repository "sha256"`},
		{name: "sha256 repository refuses sha1 client", repoFormat: formatcfg.SHA256, headers: []string{"object-format=sha1"}, wantErr: `client "sha1", repository "sha256"`},
		{name: "sha1 repository refuses sha256 client", repoFormat: formatcfg.SHA1, headers: []string{"object-format=sha256"}, wantErr: `client "sha256", repository "sha1"`},
		{name: "valueless object-format", repoFormat: formatcfg.SHA1, headers: []string{"object-format"}, wantErr: "object-format requires a value"},
		{name: "empty object-format", repoFormat: formatcfg.SHA1, headers: []string{"object-format="}, wantErr: `object format "" is not supported`},
		{name: "unknown object format", repoFormat: formatcfg.SHA1, headers: []string{"object-format=md5"}, wantErr: `object format "md5" is not supported`},
		{name: "unknown object format before a matching one", repoFormat: formatcfg.SHA256, headers: []string{"object-format=md5", "object-format=sha256"}, wantErr: `object format "md5" is not supported`},
		{name: "unknown object format after a matching one", repoFormat: formatcfg.SHA256, headers: []string{"object-format=sha256", "object-format=md5"}, wantErr: `object format "md5" is not supported`},
		{name: "valueless object-format before a matching one", repoFormat: formatcfg.SHA256, headers: []string{"object-format", "object-format=sha256"}, wantErr: "object-format requires a value"},
		{name: "valueless object-format after a matching one", repoFormat: formatcfg.SHA256, headers: []string{"object-format=sha256", "object-format"}, wantErr: "object-format requires a value"},
		{name: "two formats on one object-format line", repoFormat: formatcfg.SHA256, headers: []string{"object-format=sha1 sha256"}, wantErr: `object format "sha1 sha256" is not supported`},
	}

	for _, tc := range tests {
		for _, command := range []string{"ls-refs", "fetch"} {
			t.Run(tc.name+"/"+command, func(t *testing.T) {
				t.Parallel()

				st := memory.NewStorage(memory.WithObjectFormat(tc.repoFormat))
				head := storeEmptyCommit(t, st)
				require.NoError(t, st.SetReference(plumbing.NewHashReference("refs/heads/main", head)))

				var args []string
				if command == "fetch" {
					args = []string{"want " + head.String(), "done"}
				}
				var out bytes.Buffer
				err := UploadPack(context.TODO(), st, v2Request(t, command, tc.headers, args), ioutil.WriteNopCloser(&out), &UploadPackRequest{
					GitProtocol:  "version=2",
					StatelessRPC: true,
				})
				if tc.wantErr != "" {
					require.ErrorIs(t, err, ErrObjectFormatMismatch)
					require.ErrorContains(t, err, tc.wantErr)
					require.Empty(t, out.String())
					return
				}
				require.NoError(t, err)
				if command == "fetch" {
					require.Contains(t, out.String(), "packfile\n")
				} else {
					require.Contains(t, out.String(), head.String()+" refs/heads/main\n")
				}
			})
		}
	}
}

func TestUploadPackV2FetchObjectIDFormat(t *testing.T) {
	t.Parallel()

	sha1ID := strings.Repeat("01", 20)
	sha256ID := strings.Repeat("01", 32)

	tests := []struct {
		name       string
		repoFormat formatcfg.ObjectFormat
		header     string
		arg        string
		wantErr    string
	}{
		{name: "sha1 want in a sha256 repository", repoFormat: formatcfg.SHA256, header: "object-format=sha256", arg: "want " + sha1ID, wantErr: "sha1 id " + sha1ID + " in a sha256 repository"},
		{name: "sha1 have in a sha256 repository", repoFormat: formatcfg.SHA256, header: "object-format=sha256", arg: "have " + sha1ID, wantErr: "sha1 id " + sha1ID + " in a sha256 repository"},
		{name: "sha1 shallow in a sha256 repository", repoFormat: formatcfg.SHA256, header: "object-format=sha256", arg: "shallow " + sha1ID, wantErr: "sha1 id " + sha1ID + " in a sha256 repository"},
		{name: "sha256 want in a sha1 repository", repoFormat: formatcfg.SHA1, header: "object-format=sha1", arg: "want " + sha256ID, wantErr: "sha256 id " + sha256ID + " in a sha1 repository"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			st := memory.NewStorage(memory.WithObjectFormat(tc.repoFormat))
			head := storeEmptyCommit(t, st)
			require.NoError(t, st.SetReference(plumbing.NewHashReference("refs/heads/main", head)))

			var out bytes.Buffer
			err := UploadPack(context.TODO(), st, v2Request(t, "fetch", []string{tc.header}, []string{"want " + head.String(), tc.arg, "done"}), ioutil.WriteNopCloser(&out), &UploadPackRequest{
				GitProtocol:  "version=2",
				StatelessRPC: true,
			})

			require.ErrorIs(t, err, ErrObjectFormatMismatch)
			require.ErrorContains(t, err, tc.wantErr)
			require.Empty(t, out.String())
		})
	}
}

func TestUploadPackV2RefusesUnreadableConfig(t *testing.T) {
	t.Parallel()

	mem := memory.NewStorage(memory.WithObjectFormat(formatcfg.SHA256))
	st := configErrorStorer{Storage: mem, err: errors.New("unreadable config")}

	var out bytes.Buffer
	err := UploadPack(context.TODO(), st, v2Request(t, "ls-refs", nil, nil), ioutil.WriteNopCloser(&out), &UploadPackRequest{
		GitProtocol:  "version=2",
		StatelessRPC: true,
	})

	require.ErrorContains(t, err, "unreadable config")
	require.Empty(t, out.String())
}

// storeEmptyCommit stores a root commit with an empty tree in st's object
// format and returns its hash.
func storeEmptyCommit(t testing.TB, st *memory.Storage) plumbing.Hash {
	t.Helper()
	tree := st.NewEncodedObject()
	require.NoError(t, (&object.Tree{}).Encode(tree))
	treeHash, err := st.SetEncodedObject(tree)
	require.NoError(t, err)

	sig := object.Signature{Name: "t", Email: "t@t", When: time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)}
	commit := st.NewEncodedObject()
	require.NoError(t, (&object.Commit{Author: sig, Committer: sig, Message: "root", TreeHash: treeHash}).Encode(commit))
	h, err := st.SetEncodedObject(commit)
	require.NoError(t, err)
	return h
}
