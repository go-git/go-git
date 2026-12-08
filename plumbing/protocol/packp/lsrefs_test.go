package packp

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/format/pktline"
)

func TestLsRefsArgsEncode(t *testing.T) {
	t.Parallel()

	t.Run("all arguments", func(t *testing.T) {
		t.Parallel()
		req := &LsRefsArgs{
			Peel:        true,
			Symrefs:     true,
			Unborn:      true,
			RefPrefixes: []string{"refs/heads/", "refs/tags/"},
		}

		var buf bytes.Buffer
		require.NoError(t, req.Encode(&buf))

		got := &LsRefsArgs{}
		require.NoError(t, got.Decode(&buf))

		assert.True(t, got.Peel)
		assert.True(t, got.Symrefs)
		assert.True(t, got.Unborn)
		assert.Equal(t, []string{"refs/heads/", "refs/tags/"}, got.RefPrefixes)
	})

	t.Run("minimal request", func(t *testing.T) {
		t.Parallel()
		req := &LsRefsArgs{
			Symrefs: true,
		}

		var buf bytes.Buffer
		require.NoError(t, req.Encode(&buf))

		got := &LsRefsArgs{}
		require.NoError(t, got.Decode(&buf))

		assert.False(t, got.Peel)
		assert.True(t, got.Symrefs)
		assert.False(t, got.Unborn)
		assert.Nil(t, got.RefPrefixes)
	})

	t.Run("round trip", func(t *testing.T) {
		t.Parallel()
		req := &LsRefsArgs{
			Peel:        true,
			Symrefs:     true,
			RefPrefixes: []string{"refs/heads/"},
		}

		var buf bytes.Buffer
		require.NoError(t, req.Encode(&buf))

		got := &LsRefsArgs{}
		require.NoError(t, got.Decode(&buf))
		assert.Equal(t, req.Peel, got.Peel)
		assert.Equal(t, req.Symrefs, got.Symrefs)
		assert.Equal(t, req.Unborn, got.Unborn)
		assert.Equal(t, req.RefPrefixes, got.RefPrefixes)
	})
}

func TestLsRefsOutputDecode(t *testing.T) {
	t.Parallel()

	t.Run("simple refs", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		pktline.Writef(&buf, "6ecf0ef2c2dffb796033e5a02219af86ec6584e5 refs/heads/main\n")
		pktline.Writef(&buf, "a6930aaee06755d1bdcfd943fbf614e4d92bb0c7 refs/heads/develop\n")
		pktline.Writef(&buf, "5dc01c595e6c6ec9ccda4f6f69c131c0dd945f8c refs/tags/v1.0\n")
		pktline.WriteFlush(&buf)

		resp := &LsRefsOutput{}
		require.NoError(t, resp.Decode(&buf))
		require.Len(t, resp.References, 3)

		assert.Equal(t, "refs/heads/main", resp.References[0].Name().String())
		assert.Equal(t, plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5"), resp.References[0].Hash())
		assert.Equal(t, "refs/heads/develop", resp.References[1].Name().String())
		assert.Equal(t, "refs/tags/v1.0", resp.References[2].Name().String())
	})

	t.Run("symref-target HEAD decodes to a symbolic reference", func(t *testing.T) {
		t.Parallel()
		for _, headLine := range []string{
			"6ecf0ef2c2dffb796033e5a02219af86ec6584e5 HEAD symref-target:refs/heads/main",
			"unborn HEAD symref-target:refs/heads/main",
		} {
			var buf bytes.Buffer
			pktline.Writef(&buf, "%s\n", headLine)
			pktline.Writef(&buf, "6ecf0ef2c2dffb796033e5a02219af86ec6584e5 refs/heads/main\n")
			pktline.WriteFlush(&buf)

			resp := &LsRefsOutput{}
			require.NoError(t, resp.Decode(&buf))
			require.Len(t, resp.References, 2)

			assert.Equal(t, plumbing.SymbolicReference, resp.References[0].Type())
			assert.Equal(t, "HEAD", resp.References[0].Name().String())
			assert.Equal(t, "refs/heads/main", resp.References[0].Target().String())

			assert.Equal(t, plumbing.HashReference, resp.References[1].Type())
			assert.Equal(t, "refs/heads/main", resp.References[1].Name().String())
		}
	})

	t.Run("unborn HEAD", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name           string
			lines          []string
			wantRefs       int
			wantUnbornHead plumbing.ReferenceName
		}{
			{
				name:           "unborn HEAD",
				lines:          []string{"unborn HEAD symref-target:refs/heads/main"},
				wantRefs:       1,
				wantUnbornHead: "refs/heads/main",
			},
			{
				name: "repeated unborn HEAD keeps the last target",
				lines: []string{
					"unborn HEAD symref-target:refs/heads/main",
					"unborn HEAD symref-target:refs/heads/trunk",
				},
				wantRefs:       1,
				wantUnbornHead: "refs/heads/trunk",
			},
			{
				name:     "HEAD with an object id",
				lines:    []string{"6ecf0ef2c2dffb796033e5a02219af86ec6584e5 HEAD symref-target:refs/heads/main"},
				wantRefs: 1,
			},
			{
				name:  "unborn ref other than HEAD is ignored",
				lines: []string{"unborn refs/heads/topic symref-target:refs/heads/main"},
			},
			{
				name:  "unborn ref other than HEAD is ignored without validation",
				lines: []string{"unborn refs/heads/topic peeled:nothex"},
			},
			{
				name:  "unborn HEAD without symref-target is ignored",
				lines: []string{"unborn HEAD"},
			},
			{
				name: "unborn HEAD without symref-target keeps an earlier target",
				lines: []string{
					"unborn HEAD symref-target:refs/heads/main",
					"unborn HEAD peeled:nothex",
				},
				wantRefs:       1,
				wantUnbornHead: "refs/heads/main",
			},
			{
				name:           "unborn HEAD ignores peeled",
				lines:          []string{"unborn HEAD peeled:nothex symref-target:refs/heads/main"},
				wantRefs:       1,
				wantUnbornHead: "refs/heads/main",
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				var buf bytes.Buffer
				for _, line := range tt.lines {
					pktline.Writef(&buf, "%s\n", line)
				}
				pktline.WriteFlush(&buf)

				resp := &LsRefsOutput{}
				require.NoError(t, resp.Decode(&buf))
				assert.Len(t, resp.References, tt.wantRefs)
				assert.Equal(t, tt.wantUnbornHead, resp.UnbornHead)
				if tt.wantUnbornHead != "" {
					assert.Equal(t, tt.wantUnbornHead, resp.References[0].Target())
				}
			})
		}
	})

	t.Run("refs with peeled attribute", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		pktline.Writef(&buf, "5dc01c595e6c6ec9ccda4f6f69c131c0dd945f8c refs/tags/v1.0 peeled:c39ae07f393806ccf406ef966e9a15afc43cc36a\n")
		pktline.WriteFlush(&buf)

		resp := &LsRefsOutput{}
		require.NoError(t, resp.Decode(&buf))
		require.Len(t, resp.References, 2)

		assert.Equal(t, "refs/tags/v1.0", resp.References[0].Name().String())
		assert.Equal(t, plumbing.NewHash("5dc01c595e6c6ec9ccda4f6f69c131c0dd945f8c"), resp.References[0].Hash())

		assert.Equal(t, "refs/tags/v1.0^{}", resp.References[1].Name().String())
		assert.Equal(t, plumbing.NewHash("c39ae07f393806ccf406ef966e9a15afc43cc36a"), resp.References[1].Hash())
	})

	t.Run("names advertised by the remote are validated", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name     string
			line     string
			wantRefs []*plumbing.Reference
		}{
			{
				name: "ref name escaping refs",
				line: "6ecf0ef2c2dffb796033e5a02219af86ec6584e5 refs/heads/../../config",
			},
			{
				name: "ref name with invalid characters",
				line: "6ecf0ef2c2dffb796033e5a02219af86ec6584e5 refs/heads/ma*n",
			},
			{
				name: "one-level ref name other than HEAD",
				line: "6ecf0ef2c2dffb796033e5a02219af86ec6584e5 ORIG_HEAD",
				wantRefs: []*plumbing.Reference{
					plumbing.NewHashReference("ORIG_HEAD", plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5")),
				},
			},
			{
				name: "one-level ref name with invalid characters",
				line: "6ecf0ef2c2dffb796033e5a02219af86ec6584e5 FO*O",
			},
			{
				name: "one-level ref name @",
				line: "6ecf0ef2c2dffb796033e5a02219af86ec6584e5 @",
			},
			{
				name: "peeled entry of an invalid ref name",
				line: "5dc01c595e6c6ec9ccda4f6f69c131c0dd945f8c refs/tags/v1.0.lock peeled:c39ae07f393806ccf406ef966e9a15afc43cc36a",
			},
			{
				name: "invalid ref name is skipped before its attributes are read",
				line: "6ecf0ef2c2dffb796033e5a02219af86ec6584e5 refs/heads/ma*n peeled:nothex",
			},
			{
				name: "symref-target escaping refs",
				line: "6ecf0ef2c2dffb796033e5a02219af86ec6584e5 HEAD symref-target:refs/heads/../../config",
				wantRefs: []*plumbing.Reference{
					plumbing.NewHashReference(plumbing.HEAD, plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5")),
				},
			},
			{
				name: "symref-target with invalid characters",
				line: "6ecf0ef2c2dffb796033e5a02219af86ec6584e5 HEAD symref-target:refs/heads/ma*n",
				wantRefs: []*plumbing.Reference{
					plumbing.NewHashReference(plumbing.HEAD, plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5")),
				},
			},
			{
				name: "one-level symref-target",
				line: "6ecf0ef2c2dffb796033e5a02219af86ec6584e5 refs/remotes/origin/HEAD symref-target:HEAD",
				wantRefs: []*plumbing.Reference{
					plumbing.NewHashReference("refs/remotes/origin/HEAD", plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5")),
				},
			},
			{
				name: "invalid symref-target after a valid one",
				line: "6ecf0ef2c2dffb796033e5a02219af86ec6584e5 HEAD symref-target:refs/heads/main symref-target:../../config",
				wantRefs: []*plumbing.Reference{
					plumbing.NewSymbolicReference(plumbing.HEAD, "refs/heads/main"),
				},
			},
			{
				name: "empty ref name between two spaces",
				line: "6ecf0ef2c2dffb796033e5a02219af86ec6584e5  refs/heads/main",
			},
			{
				name: "non-ASCII space inside a ref name",
				line: "6ecf0ef2c2dffb796033e5a02219af86ec6584e5 refs/heads/a\u00a0b",
				wantRefs: []*plumbing.Reference{
					plumbing.NewHashReference("refs/heads/a\u00a0b", plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5")),
				},
			},
			{
				name: "unborn line with an empty field before HEAD",
				line: "unborn  HEAD symref-target:refs/heads/main",
			},
			{
				name: "unborn symref-target escaping refs",
				line: "unborn HEAD symref-target:../../config",
			},
			{
				name: "unborn HEAD reads only its first symref-target",
				line: "unborn HEAD symref-target:../../config symref-target:refs/heads/main",
			},
			{
				name: "unborn symref-target with invalid characters",
				line: "unborn HEAD symref-target:refs/heads/this*is*invalid",
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				var buf bytes.Buffer
				pktline.Writef(&buf, "%s\n", tt.line)
				pktline.WriteFlush(&buf)

				resp := &LsRefsOutput{}
				require.NoError(t, resp.Decode(&buf))
				assert.Equal(t, tt.wantRefs, resp.References)
				assert.Empty(t, resp.UnbornHead)
			})
		}
	})

	t.Run("malformed lines are rejected", func(t *testing.T) {
		t.Parallel()
		for name, line := range map[string]string{
			"invalid object id":        "nothex refs/heads/main",
			"short even-length oid":    "abcd refs/heads/main",
			"missing refname":          "6ecf0ef2c2dffb796033e5a02219af86ec6584e5",
			"malformed peeled":         "6ecf0ef2c2dffb796033e5a02219af86ec6584e5 refs/tags/v1.0 peeled:nothex",
			"short even-length peeled": "6ecf0ef2c2dffb796033e5a02219af86ec6584e5 refs/tags/v1.0 peeled:abcd",
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				var buf bytes.Buffer
				pktline.Writef(&buf, "%s\n", line)
				pktline.WriteFlush(&buf)

				resp := &LsRefsOutput{}
				require.Error(t, resp.Decode(&buf))
			})
		}
	})
}

func TestParseLsRefsLineBoundsQuotedInput(t *testing.T) {
	t.Parallel()

	const oid = "6ecf0ef2c2dffb796033e5a02219af86ec6584e5"
	long := strings.Repeat("\x00", 1<<20)
	for name, line := range map[string]string{
		"malformed ref line":  long,
		"malformed object id": long + " refs/heads/main",
		"malformed peeled":    oid + " refs/tags/v1 peeled:" + long,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, _, err := parseLsRefsLine(line)
			require.ErrorContains(t, err, name)
			assert.Less(t, len(err.Error()), 4*maxQuotedLen+64)
			assert.True(t, strings.HasSuffix(err.Error(), "..."), err.Error()[len(err.Error())-16:])
		})
	}
}

func TestLsRefsOutputEncode(t *testing.T) {
	t.Parallel()

	t.Run("simple refs", func(t *testing.T) {
		t.Parallel()
		resp := &LsRefsOutput{
			References: []*plumbing.Reference{
				plumbing.NewHashReference("refs/heads/main", plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5")),
				plumbing.NewHashReference("refs/heads/develop", plumbing.NewHash("a6930aaee06755d1bdcfd943fbf614e4d92bb0c7")),
			},
		}

		var buf bytes.Buffer
		require.NoError(t, resp.Encode(&buf))
		pktline.WriteFlush(&buf)

		got := &LsRefsOutput{}
		require.NoError(t, got.Decode(&buf))
		require.Len(t, got.References, 2)
		assert.Equal(t, "refs/heads/main", got.References[0].Name().String())
		assert.Equal(t, "refs/heads/develop", got.References[1].Name().String())
	})

	t.Run("symbolic reference", func(t *testing.T) {
		t.Parallel()
		resp := &LsRefsOutput{
			References: []*plumbing.Reference{
				plumbing.NewSymbolicReference("HEAD", "refs/heads/main"),
				plumbing.NewHashReference("refs/heads/main", plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5")),
			},
		}

		var buf bytes.Buffer
		require.NoError(t, resp.Encode(&buf))
		pktline.WriteFlush(&buf)

		got := &LsRefsOutput{}
		require.NoError(t, got.Decode(&buf))
		require.Len(t, got.References, 2)

		assert.Equal(t, plumbing.SymbolicReference, got.References[0].Type())
		assert.Equal(t, "HEAD", got.References[0].Name().String())
		assert.Equal(t, "refs/heads/main", got.References[0].Target().String())

		assert.Equal(t, plumbing.HashReference, got.References[1].Type())
		assert.Equal(t, "refs/heads/main", got.References[1].Name().String())
	})

	t.Run("round trip with unborn HEAD", func(t *testing.T) {
		t.Parallel()
		resp := &LsRefsOutput{
			References: []*plumbing.Reference{plumbing.NewSymbolicReference("HEAD", "refs/heads/main")},
			UnbornHead: "refs/heads/main",
		}

		var buf bytes.Buffer
		require.NoError(t, resp.Encode(&buf))
		pktline.WriteFlush(&buf)

		got := &LsRefsOutput{}
		require.NoError(t, got.Decode(&buf))
		assert.Equal(t, resp, got)
	})

	t.Run("symbolic reference with unknown target is left out", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name       string
			ref        *plumbing.Reference
			unbornHead plumbing.ReferenceName
		}{
			{
				name: "HEAD not reported unborn",
				ref:  plumbing.NewSymbolicReference("HEAD", "refs/heads/main"),
			},
			{
				name:       "HEAD reported unborn on another target",
				ref:        plumbing.NewSymbolicReference("HEAD", "refs/heads/main"),
				unbornHead: "refs/heads/trunk",
			},
			{
				name:       "ref other than HEAD",
				ref:        plumbing.NewSymbolicReference("refs/remotes/origin/HEAD", "refs/heads/main"),
				unbornHead: "refs/heads/main",
			},
			{
				name: "HEAD with empty target",
				ref:  plumbing.NewSymbolicReference("HEAD", ""),
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				develop := plumbing.NewHashReference("refs/heads/develop", plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5"))
				release := plumbing.NewHashReference("refs/heads/release", plumbing.NewHash("a6930aaee06755d1bdcfd943fbf614e4d92bb0c7"))
				resp := &LsRefsOutput{
					References: []*plumbing.Reference{develop, tt.ref, release},
					UnbornHead: tt.unbornHead,
				}

				var buf bytes.Buffer
				require.NoError(t, resp.Encode(&buf))

				var want bytes.Buffer
				require.NoError(t, (&LsRefsOutput{References: []*plumbing.Reference{develop, release}}).Encode(&want))
				assert.Equal(t, want.String(), buf.String())
			})
		}
	})

	t.Run("round trip with peeled refs", func(t *testing.T) {
		t.Parallel()
		resp := &LsRefsOutput{
			References: []*plumbing.Reference{
				plumbing.NewHashReference("refs/tags/v1.0", plumbing.NewHash("5dc01c595e6c6ec9ccda4f6f69c131c0dd945f8c")),
				plumbing.NewHashReference("refs/tags/v1.0^{}", plumbing.NewHash("c39ae07f393806ccf406ef966e9a15afc43cc36a")),
			},
		}

		var buf bytes.Buffer
		require.NoError(t, resp.Encode(&buf))
		pktline.WriteFlush(&buf)

		got := &LsRefsOutput{}
		require.NoError(t, got.Decode(&buf))
		require.Len(t, got.References, 2)
		assert.Equal(t, "refs/tags/v1.0", got.References[0].Name().String())
		assert.Equal(t, "refs/tags/v1.0^{}", got.References[1].Name().String())
		assert.Equal(t, plumbing.NewHash("c39ae07f393806ccf406ef966e9a15afc43cc36a"), got.References[1].Hash())
	})
}

func TestLsRefsArgsEncodeRejectsInvalidRefPrefix(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		prefix string
	}{
		{name: "empty", prefix: ""},
		{name: "newline", prefix: "refs/heads/\n"},
		{name: "embedded newline injection", prefix: "refs/heads/\n0000evil"},
		{name: "space", prefix: "refs/heads/ x"},
		{name: "tab", prefix: "refs/heads/\tx"},
		{name: "nul", prefix: "refs/heads/\x00"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			args := &LsRefsArgs{RefPrefixes: []string{tc.prefix}}
			var buf bytes.Buffer
			err := args.Encode(&buf)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "ref-prefix")
			// Nothing partial must reach the wire for the rejected prefix.
			assert.NotContains(t, buf.String(), "evil")
		})
	}
}

func TestLsRefsArgsEncodeInvalidRefPrefixIsAllOrNothing(t *testing.T) {
	t.Parallel()

	// An invalid prefix after valid ones (and after the peel/symrefs flags) must
	// leave nothing on the stream: validation happens before any write.
	args := &LsRefsArgs{
		Peel:        true,
		Symrefs:     true,
		RefPrefixes: []string{"refs/heads/", "refs/tags/", "refs/heads/\n0000evil"},
	}
	var buf bytes.Buffer
	err := args.Encode(&buf)
	require.Error(t, err)
	assert.Empty(t, buf.Bytes(),
		"Encode must not write the earlier valid arguments before rejecting a later prefix")
}

func TestLsRefsArgsEncodeValidRefPrefix(t *testing.T) {
	t.Parallel()

	args := &LsRefsArgs{RefPrefixes: []string{"refs/heads/", "HEAD"}}
	var buf bytes.Buffer
	require.NoError(t, args.Encode(&buf))
	assert.Contains(t, buf.String(), "ref-prefix refs/heads/")
	assert.Contains(t, buf.String(), "ref-prefix HEAD")
	assert.Equal(t, 2, strings.Count(buf.String(), "ref-prefix "))
}
