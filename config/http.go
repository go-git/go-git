package config

import (
	"bytes"
	"cmp"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/go-git/gcfg/v2"

	format "github.com/go-git/go-git/v6/plumbing/format/config"
)

type httpHeader struct {
	scope, value string
}

func (c *Config) groupedHeaders() []httpHeader {
	if c.Raw == nil {
		return c.httpHeaders
	}
	var headers []httpHeader
	add := func(scope string, opts format.Options) {
		for _, opt := range opts {
			if opt.IsKey("extraHeader") {
				headers = append(headers, httpHeader{scope, opt.Value})
			}
		}
	}
	for _, s := range c.Raw.Sections {
		if s.IsName("http") {
			add("", s.Options)
			for _, sub := range s.Subsections {
				add(sub.Name, sub.Options)
			}
		}
	}
	return headers
}

func (c *Config) unmarshalHTTPHeaders(data []byte) error {
	c.httpHeaders = nil
	// Only mixed scopes can lose order in the format decoder.
	grouped := c.groupedHeaders()
	if len(grouped) < 2 || grouped[0].scope == grouped[len(grouped)-1].scope {
		return nil
	}
	err := gcfg.ReadWithCallback(bytes.NewReader(data), func(section, scope, key, value string, _ bool) error {
		if strings.EqualFold(section, "http") && strings.EqualFold(key, "extraHeader") {
			c.httpHeaders = append(c.httpHeaders, httpHeader{scope, value})
		}
		return nil
	})
	if slices.Equal(c.httpHeaders, grouped) {
		c.httpHeaders = nil
	}
	return err
}

// Raw is editable. Replay its current values in the original scope order
// so removing a credential from Raw cannot leave it active.
func (c *Config) orderedHeaders() []httpHeader {
	grouped := c.groupedHeaders()
	if c.Raw == nil || len(c.httpHeaders) == 0 {
		return grouped
	}
	byScope := make(map[string][]httpHeader)
	for _, h := range grouped {
		byScope[h.scope] = append(byScope[h.scope], h)
	}
	ordered := make([]httpHeader, 0, len(grouped))
	for _, h := range c.httpHeaders {
		if left := byScope[h.scope]; len(left) > 0 {
			ordered = append(ordered, left[0])
			byScope[h.scope] = left[1:]
		}
	}
	for _, h := range grouped {
		ordered = append(ordered, byScope[h.scope]...)
		delete(byScope, h.scope)
	}
	return ordered
}

func (c *Config) rawWithOrderedHeaders() *format.Config {
	if len(c.httpHeaders) == 0 {
		return c.Raw
	}
	headers := c.orderedHeaders()
	if slices.Equal(headers, c.groupedHeaders()) {
		return c.Raw
	}
	// Encode a view with repeated section headers, leaving Raw's lookup
	// semantics and unrelated options intact.
	out := *c.Raw
	out.Sections = slices.Clone(c.Raw.Sections)
	for i, section := range out.Sections {
		if section.IsName("http") {
			s := *section
			s.RemoveOption("extraHeader")
			s.Subsections = nil
			for _, sub := range section.Subsections {
				ss := *sub
				ss.RemoveOption("extraHeader")
				if len(ss.Options) > 0 || len(sub.Options) == 0 {
					s.Subsections = append(s.Subsections, &ss)
				}
			}
			out.Sections[i] = &s
		}
	}
	for _, h := range headers {
		s := &format.Section{Name: "http"}
		if h.scope == "" {
			s.AddOption("extraHeader", h.value)
		} else {
			s.Subsection(h.scope).AddOption("extraHeader", h.value)
		}
		out.Sections = append(out.Sections, s)
	}
	return &out
}

type httpMatch struct {
	host, path, user int
}

// HTTPExtraHeaders returns the http.extraHeader values for the repository
// URL in request order. An empty value resets the headers accumulated so far.
func (c *Config) HTTPExtraHeaders(target *url.URL) []string {
	if target == nil || (target.Scheme != "http" && target.Scheme != "https") {
		return nil
	}
	var headers []string
	var best, current httpMatch
	var scope string
	matches := true
	for _, h := range c.orderedHeaders() {
		if h.scope != scope {
			scope = h.scope
			current, matches = matchHTTPURL(scope, target)
		}
		// Git accumulates equally or more specific entries as it reads
		// them. A later, weaker match cannot even reset the list.
		if !matches || cmp.Or(current.host-best.host, current.path-best.path, current.user-best.user) < 0 {
			continue
		}
		best = current
		if h.value == "" {
			headers = nil
		} else {
			headers = append(headers, h.value)
		}
	}
	return headers
}

func matchHTTPURL(scope string, target *url.URL) (httpMatch, bool) {
	var m httpMatch
	if scope == "" {
		return m, true
	}
	u, err := url.Parse(scope)
	if err != nil || u.Scheme != target.Scheme || u.Hostname() == "" {
		return m, false
	}
	if port := httpPort(u); port < 0 || port != httpPort(target) {
		return m, false
	}
	host := u.Hostname()
	labels := strings.Split(host, ".")
	want := strings.Split(target.Hostname(), ".")
	if len(labels) != len(want) {
		return m, false
	}
	for i, label := range labels {
		if label == "*" && want[i] != "" {
			continue
		}
		if !strings.EqualFold(label, want[i]) {
			return m, false
		}
	}
	m.host = len(host)
	if u.User != nil {
		if target.User == nil || u.User.Username() != target.User.Username() {
			return m, false
		}
		m.user = 1
	}
	path, ok := httpPath(u)
	actual, valid := httpPath(target)
	if !ok || !valid || (actual != path && !strings.HasPrefix(actual, path+"/")) {
		return m, false
	}
	m.path = len(path)
	return m, true
}

func httpPort(u *url.URL) int {
	if u.Port() != "" {
		n, err := strconv.ParseUint(u.Port(), 10, 16)
		if err != nil || n == 0 {
			return -1
		}
		return int(n)
	}
	if u.Scheme == "https" {
		return 443
	}
	return 80
}

// Git includes query and fragment in the path comparison. Only literal
// slashes are segment boundaries, and adjacent slashes remain distinct.
func httpPath(u *url.URL) (string, bool) {
	path := u.EscapedPath()
	if path == "" {
		path = "/"
	}
	if u.RawQuery != "" || u.ForceQuery {
		path += "?" + u.RawQuery
	}
	if u.Fragment != "" {
		path += "#" + u.EscapedFragment()
	}
	// Decode unreserved bytes only. A literal ':' and "%3A", for
	// example, select different repositories in Git.
	const unreserved = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-._~"
	var normalized strings.Builder
	for i := 0; i < len(path); i++ {
		if path[i] != '%' {
			normalized.WriteByte(path[i])
			continue
		}
		if i+3 > len(path) {
			return "", false
		}
		escape := path[i : i+3]
		b, err := url.PathUnescape(escape)
		if err != nil {
			return "", false
		}
		if strings.IndexByte(unreserved, b[0]) >= 0 {
			normalized.WriteString(b)
		} else {
			normalized.WriteString(strings.ToUpper(escape))
		}
		i += 2
	}
	var parts []string
	for p := range strings.SplitSeq(strings.TrimPrefix(normalized.String(), "/"), "/") {
		switch p {
		case ".":
		case "..":
			if len(parts) == 0 {
				return "", false
			}
			parts = parts[:len(parts)-1]
		default:
			parts = append(parts, p)
		}
	}
	return strings.TrimSuffix("/"+strings.Join(parts, "/"), "/"), true
}
