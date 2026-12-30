package config

import (
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHTTPExtraHeaderURLMatch(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		scope, target string
		match         bool
	}{
		{"https://EXAMPLE.com/", "https://example.com:443/repo", true},
		{"http://example.com:80", "http://user:pass@example.com", true},
		{"http://example.com", "https://example.com", false},
		{"https://example.com", "https://example.com:444", false},
		{"https://example.com", "https://example.com.evil", false},
		{"https://*.example.com", "https://x.example.com/r", true},
		{"https://*.example.com", "https://x.y.example.com/r", false},
		{"https://*.example.com", "https://example.com/r", false},
		{"https://user:ignored@example.com", "https://user:p@example.com", true},
		{"https://User@example.com", "https://user@example.com", false},
		{"https://user@example.com", "https://example.com", false},
		{"https://example.com/a/", "https://example.com/a", true},
		{"https://example.com/a", "https://example.com/a/b", true},
		{"https://example.com/a", "https://example.com/ab", false},
		{"https://example.com/a", "https://example.com/A", false},
		{"https://example.com/a", "https://example.com/a%2Fb", false},
		{"https://example.com/a/b", "https://example.com/a//b", false},
		{"https://example.com/a/b", "https://example.com/a/./%62", true},
		{"https://example.com/a", "https://example.com/a/%2e%2e/b", false},
		{"https://example.com/a%2Fb", "https://example.com/a%2fb", true},
		{"https://example.com/a", "https://example.com/a?x", false},
		{"https://example.com/a%3Ab", "https://example.com/a:b", false},
		{"https://example.com/a%3Fb", "https://example.com/a?b", false},
		{"https://example.com/%7e", "https://example.com/~", true},
		{"https://example.com:65536", "https://example.com:65536", false},
		{"https://example.com", "ssh://example.com", false},
		{"https://example.com:bad", "https://example.com", false},
		{"bad", "https://example.com", false},
	} {
		t.Run(tc.scope+"-"+tc.target, func(t *testing.T) {
			t.Parallel()
			c := NewConfig()
			c.Raw.AddOption("HTTP", tc.scope, "ExtraHeader", "X: yes")
			u, err := url.Parse(tc.target)
			require.NoError(t, err)
			assert.Equal(t, tc.match, len(c.HTTPExtraHeaders(u)) == 1)
		})
	}
}

func TestHTTPExtraHeaderOrder(t *testing.T) {
	t.Parallel()
	u, err := url.Parse("https://user@foo.example.com/a/repo")
	require.NoError(t, err)
	const (
		all        = "[http]\n extraHeader = X: all\n"
		host       = "[HTTP \"https://foo.example.com\"]\n ExtraHeader = X: host\n"
		equal      = "[http \"https://foo.example.com/\"]\n extraHeader = X: equal\n"
		path       = "[http \"https://foo.example.com/a/\"]\n extraHeader = X: path\n"
		user       = "[http \"https://user@foo.example.com\"]\n extraHeader = X: user\n"
		both       = "[http \"https://user@foo.example.com/a\"]\n extraHeader = X: both\n"
		wild       = "[http \"https://*.example.com/a\"]\n extraHeader = X: wildcard\n"
		reset      = "[http]\n extraHeader =\n"
		resetHost  = "[http \"https://foo.example.com\"]\n extraHeader =\n"
		resetOther = "[http \"https://other.example.com\"]\n extraHeader =\n"
	)
	for _, tc := range []struct {
		name, data string
		want       []string
	}{
		{"duplicates", all + all, []string{"X: all", "X: all"}},
		{"reset and append", all + reset + all, []string{"X: all"}},
		{"unmatched reset", all + resetOther + all, []string{"X: all", "X: all"}},
		{"increasing specificity", all + host + path, []string{"X: all", "X: host", "X: path"}},
		{"decreasing specificity", path + host + all, []string{"X: path"}},
		{"later global", host + all + path, []string{"X: host", "X: path"}},
		{"matched reset", all + resetHost + all, nil},
		{"weaker reset", host + reset + path, []string{"X: host", "X: path"}},
		{"equivalent scopes", host + equal + host, []string{"X: host", "X: equal", "X: host"}},
		{"longer path beats user", user + path + host + both, []string{"X: user", "X: path", "X: both"}},
		{"user breaks tie", path + user + both + path, []string{"X: path", "X: both"}},
		{"interleaved", all + path + all + path, []string{"X: all", "X: path", "X: path"}},
		{"same rank reset", host + resetHost + equal, []string{"X: equal"}},
		{"shorter wildcard", host + wild, []string{"X: host"}},
		{"longer host", wild + host, []string{"X: wildcard", "X: host"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg, err := ReadConfig(strings.NewReader(tc.data))
			require.NoError(t, err)
			for range 2 {
				assert.Equal(t, tc.want, cfg.HTTPExtraHeaders(u))
				b, err := cfg.Marshal()
				require.NoError(t, err)
				require.NoError(t, cfg.Unmarshal(b))
			}
		})
	}
}

func TestHTTPExtraHeaderMerge(t *testing.T) {
	t.Parallel()
	u, err := url.Parse("https://host/repo")
	require.NoError(t, err)
	base, err := ReadConfig(strings.NewReader("[http]\n extraHeader = X: base\n"))
	require.NoError(t, err)
	overlay, err := ReadConfig(strings.NewReader(`[http "https://host"]
	extraHeader =
	extraHeader = X: new
	extraHeader = X: next
`))
	require.NoError(t, err)
	merged := Merge(base, overlay)
	want := []string{"X: new", "X: next"}
	assert.Equal(t, want, merged.HTTPExtraHeaders(u))
	b, err := merged.Marshal()
	require.NoError(t, err)
	require.NoError(t, merged.Unmarshal(b))
	assert.Equal(t, want, merged.HTTPExtraHeaders(u))
	assert.Equal(t, []string{"X: base"}, base.HTTPExtraHeaders(u))
}

func TestHTTPExtraHeaderRawEdits(t *testing.T) {
	t.Parallel()
	u, err := url.Parse("https://host/repo")
	require.NoError(t, err)
	cfg, err := ReadConfig(strings.NewReader(`[http "https://host"]
	extraHeader = Authorization: secret
	other = kept
[http]
	extraHeader = X: all
	another = retained
`))
	require.NoError(t, err)
	b, err := cfg.Marshal()
	require.NoError(t, err)
	require.NoError(t, cfg.Unmarshal(b))
	assert.Equal(t, []string{"Authorization: secret"}, cfg.HTTPExtraHeaders(u))
	http := cfg.Raw.Section("http")
	assert.Equal(t, "retained", http.Option("another"))
	assert.Equal(t, "kept", http.Subsection("https://host").Option("other"))
	http.Subsection("https://host").RemoveOption("extraHeader")
	assert.Equal(t, []string{"X: all"}, cfg.HTTPExtraHeaders(u))
	b, err = cfg.Marshal()
	require.NoError(t, err)
	assert.NotContains(t, string(b), "secret")
}
