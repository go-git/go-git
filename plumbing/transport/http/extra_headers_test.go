package http

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	internal "github.com/go-git/go-git/v6/internal/transport"
	"github.com/go-git/go-git/v6/plumbing/transport"
)

func TestHTTPExtraHeaderAuth(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		headers []string
		want    []string
	}{
		{"no override", []string{"X-A: one"}, []string{"Bearer hook"}},
		{"custom authorization", []string{"authorization: first", "AUTHORIZATION: second"}, []string{"first", "second"}},
		{"suppress authorization", []string{"Authorization:"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			base, seen := movedRepoServer(t, "/repo.git", "/moved.git")
			ctx := internal.WithHTTPExtraHeaders(t.Context(), tc.headers)
			sess, err := handshakeFor(t, base, clone{ctx: ctx, user: "url", pass: "pass"}, Options{
				Client: &http.Client{},
				Credentials: ForRepositoryOrigin(func(r *http.Request) error {
					r.Header.Set("X-Hook", "preserved")
					return (&TokenAuth{Token: "hook"}).Authorizer(r)
				}),
			})
			require.NoError(t, err)
			defer sess.Close()
			packRequest(t, sess, seen)
			require.Len(t, seen.all(), 3)
			for _, r := range seen.all() {
				assert.Equal(t, tc.want, r.Header.Values("Authorization"))
				assert.Equal(t, "preserved", r.Header.Get("X-Hook"))
			}
		})
	}
}

func TestHTTPExtraHeaderCrossOrigin(t *testing.T) {
	t.Parallel()
	origin, target, seen := redirectPair(t, http.StatusFound, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer target" {
			challenge(w)
			return
		}
		writeAdvert(w, transport.UploadPackService)
	})
	hook := newHook("target", target)
	ctx := internal.WithHTTPExtraHeaders(t.Context(), []string{"Authorization: Bearer origin", "X-Private: secret", "User-Agent: secret", "Host: private.example"})
	sess, err := handshakeFor(t, origin, clone{ctx: ctx}, Options{Credentials: hook.fn})
	require.NoError(t, err)
	defer sess.Close()
	packRequest(t, sess, seen)
	reqs := seen.all()
	require.Len(t, reqs, 3)
	for i, r := range reqs {
		assert.NotEqual(t, "private.example", r.Host)
		assert.Empty(t, r.Header.Get("X-Private"))
		assert.NotContains(t, r.Header.Values("User-Agent"), "secret")
		if i == 0 {
			assert.Empty(t, r.Header.Get("Authorization"))
		} else {
			assert.Equal(t, []string{"Bearer target"}, r.Header.Values("Authorization"))
		}
	}
}

func TestHTTPExtraHeaderDropped(t *testing.T) {
	t.Parallel()
	origin, _, _ := redirectPair(t, http.StatusFound, func(w http.ResponseWriter, _ *http.Request) { challenge(w) })
	for _, field := range []string{"Authorization: dummy", "X-Test: test"} {
		ctx := internal.WithHTTPExtraHeaders(context.Background(), []string{field})
		_, err := handshakeFor(t, origin, clone{ctx: ctx}, Options{})
		require.ErrorIs(t, err, transport.ErrAuthenticationRequired)
		var dropped *transport.CredentialsDroppedError
		assert.Equal(t, field == "Authorization: dummy", errors.As(err, &dropped))
	}
}

func TestHTTPExtraHeaderInvalid(t *testing.T) {
	t.Parallel()
	base, seen := advertServer(t)
	for _, field := range []string{"X: secret\r\nOther: injected", "X: secret\x00", "Bad Name: secret"} {
		ctx := internal.WithHTTPExtraHeaders(t.Context(), []string{field})
		_, err := handshakeFor(t, base, clone{ctx: ctx}, Options{})
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "secret")
	}
	assert.Empty(t, seen.all())
}

func TestHTTPExtraHeaderTraceFilter(t *testing.T) {
	t.Parallel()
	req := httptest.NewRequest(http.MethodPost, "http://example.com/repo", nil)
	req.Header.Set("User-Agent", "default")
	req.Header.Set("Accept", "protocol")
	headers, err := parseExtraHeaders([]string{
		"Authorization: secret", "User-Agent: private", "Accept: custom",
		"Host: private.example", "X-Extra:first", "X-Extra:", "X-Empty;", "ignored",
	})
	require.NoError(t, err)
	req = headers.apply(req)
	assert.Equal(t, "private.example", req.Host)
	assert.Equal(t, "private", req.Header.Get("User-Agent"))
	assert.Equal(t, []string{"custom", "protocol"}, req.Header.Values("Accept"))
	assert.Equal(t, []string{"first"}, req.Header.Values("X-Extra"))
	assert.Equal(t, []string{""}, req.Header.Values("X-Empty"))
	assert.Equal(t, http.Header{"User-Agent": {"default"}, "Accept": {"protocol"}}, filteredRequestHeaders(req))
}

func TestHTTPExtraHeaderAuthorizerError(t *testing.T) {
	t.Parallel()
	base, seen := advertServer(t)
	ctx := internal.WithHTTPExtraHeaders(t.Context(), []string{"Authorization: dummy"})
	denied := errors.New("denied")
	_, err := handshakeFor(t, base, clone{ctx: ctx}, Options{
		Credentials: ForRepositoryOrigin(func(*http.Request) error { return denied }),
	})
	require.ErrorIs(t, err, denied)
	assert.Empty(t, seen.all())
}
