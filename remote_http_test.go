package git

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/go-git/go-billy/v6/memfs"
	"github.com/go-git/go-billy/v6/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v6/backend"
	"github.com/go-git/go-git/v6/config"
	internal "github.com/go-git/go-git/v6/internal/transport"
	"github.com/go-git/go-git/v6/plumbing/cache"
	"github.com/go-git/go-git/v6/plumbing/transport"
	"github.com/go-git/go-git/v6/storage/filesystem"
	"github.com/go-git/go-git/v6/storage/memory"
)

func TestHTTPExtraHeaderFetchAndPush(t *testing.T) {
	t.Parallel()

	upstream, err := Init(memory.NewStorage(), WithWorkTree(memfs.New()))
	require.NoError(t, err)
	defer func() { _ = upstream.Close() }()
	createCommit(t, upstream)
	handler := backend.New(transport.MapLoader{"repo.git": upstream.Storer})

	var mu sync.Mutex
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Method + " " + r.URL.RequestURI()
		mu.Lock()
		requests = append(requests, key)
		mu.Unlock()
		assert.Equal(t, []string{"one", "two:three"}, r.Header.Values("X-Test"), key)
		assert.Equal(t, []string{"Bearer dummy"}, r.Header.Values("Authorization"), key)
		// The backend requires authentication for receive-pack. Let a
		// missing header fail the assertion without masking the POST.
		r.Header.Set("Authorization", "Bearer backend")
		handler.ServeHTTP(w, r)
	}))
	defer server.Close()

	fs := memfs.New()
	local, err := Init(filesystem.NewStorage(fs, cache.NewObjectLRUDefault()))
	require.NoError(t, err)
	defer func() { _ = local.Close() }()
	cfg := fmt.Sprintf(`[http]
	extraHeader = X-Test: one
	extraHeader = X-Test: two:three
[http "%s/"]
	extraheader = Authorization: Bearer dummy
[http "%s/other"]
	extraHeader = X-Test: wrong
[remote "origin"]
	url = %s/other
	fetch = +refs/heads/*:refs/remotes/origin/*
`, server.URL, server.URL, server.URL)
	require.NoError(t, util.WriteFile(fs, "config", []byte(cfg), 0o600))
	url := server.URL + "/repo.git"
	require.NoError(t, local.Fetch(&FetchOptions{RemoteURL: url}))
	require.NoError(t, local.Push(&PushOptions{
		RemoteURL: url,
		RefSpecs:  []config.RefSpec{"refs/remotes/origin/master:refs/heads/published"},
	}))

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []string{
		"GET /repo.git/info/refs?service=git-upload-pack",
		"POST /repo.git/git-upload-pack",
		"POST /repo.git/git-upload-pack",
		"GET /repo.git/info/refs?service=git-receive-pack",
		"POST /repo.git/git-receive-pack",
	}, requests)
}

func TestHTTPExtraHeaderIsolation(t *testing.T) {
	t.Parallel()
	st := memory.NewStorage()
	cfg, err := st.Config()
	require.NoError(t, err)
	remote := NewRemote(st, &config.RemoteConfig{Name: "origin"})
	for _, tc := range []struct {
		url  string
		want []string
	}{
		{"https://example.org/team/repo", []string{"X: first"}},
		{"https://example.org/other", nil},
		{"ssh://example.org/team/repo", nil},
		{"file:///team/repo", nil},
	} {
		u, err := transport.ParseURL(tc.url)
		require.NoError(t, err)
		req := &transport.Request{URL: u, Command: transport.UploadPackService}
		section := cfg.Raw.Section("http").Subsection("https://example.org/team")
		section.SetOption("extraHeader", "X: first")
		ctx := remote.packContext(t.Context(), req)
		section.RemoveOption("extraHeader")
		assert.Equal(t, tc.want, internal.HTTPExtraHeaders(ctx))
		assert.Empty(t, internal.HTTPExtraHeaders(remote.packContext(t.Context(), req)))
	}
}
