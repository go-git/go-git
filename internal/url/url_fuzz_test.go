package url

import (
	"regexp"
	"testing"
)

// FuzzURLScanner compares the URL scanners with equivalent regular
// expressions, checking both matches and extracted components.
//
// The oracle expressions and seed corpus are local to the target because
// OSS-Fuzz builds it without the package's other test files. See tests/fuzz.
func FuzzURLScanner(f *testing.F) {
	oracleScheme := regexp.MustCompile(`://`)
	// OSS-Fuzz removes all non-Fuzz top-level functions and declarations.
	// Keep this oracle and its regexps inside the target; the ordinary
	// scanner tests carry a separate copy so neither depends on the other.
	bracketStart := regexp.MustCompile(`@\[`)
	bracketHost := regexp.MustCompile(`^\[[^\]]*\]`)
	hostPath := regexp.MustCompile(`(?s)^([^:]*):(.*)$`)
	userHost := regexp.MustCompile(`(?s)^(.*)@([^@]*)$`)
	// The oracle runs its expressions on []byte. go-118-fuzz-build compiles
	// every package with -d=libfuzzer, which hooks each unequal string
	// comparison and copies both operands for libFuzzer. The regexp string
	// input decodes each rune with utf8.DecodeRuneInString(s[pos:]), whose
	// s != "" check then copies the rest of the input per rune and turns a
	// long endpoint into a timeout. Byte slice comparisons are not hooked.
	findIndex := func(re *regexp.Regexp, s string) []int { return re.FindIndex([]byte(s)) }
	findSubmatch := func(re *regexp.Regexp, s string) []string {
		loc := re.FindSubmatchIndex([]byte(s))
		if loc == nil {
			return nil
		}
		m := make([]string, len(loc)/2)
		for i := range m {
			if loc[2*i] >= 0 {
				m[i] = s[loc[2*i]:loc[2*i+1]]
			}
		}
		return m
	}
	oracleSCPComponents := func(s string) []string {
		start := 0
		if loc := findIndex(bracketStart, s); loc != nil {
			start = loc[0] + 1
		}
		offset := 0
		if loc := findIndex(bracketHost, s[start:]); loc != nil {
			offset = start + loc[1]
		}
		m := findSubmatch(hostPath, s[offset:])
		if m == nil {
			return nil
		}
		authority := s[:offset+len(m[1])]
		start = 0
		if loc := findIndex(bracketStart, authority); loc != nil {
			start = loc[0] + 1
		}
		if loc := findIndex(bracketHost, authority[start:]); loc != nil {
			user := ""
			if start > 0 {
				user = authority[:start-1]
			}
			return []string{s, user, authority[start : start+loc[1]], m[2]}
		}
		if parts := findSubmatch(userHost, authority); parts != nil {
			return []string{s, parts[1], parts[2], m[2]}
		}
		return []string{s, "", authority, m[2]}
	}

	for _, seed := range []string{
		"", ":", "://", "a://", "a://b", "a:b://c", "://a", "a:/b", "a:",
		"git@host:a://b", "/abs/a://b", "./foo://bar",
		"ssh://git@github.com/user/repository.git",
		"http://git:pass@github.com:8080/user/repository.git?foo#bar",
		"a@b:c", "a@b@c:d", "@host:p", "a@:path", "a@@b:c", "@:p", "a@b",
		":", "a@:", "[a]:", "@:",
		"host:path", ":path", "host:", "ho st:path", "ho\tst:path",
		"ho\nst:path", "ho\rst:path", "ho\fst:path", "ho\vst:path",
		"ho\x00st:path", "ho\xffst:path", "h\xc3\xa9st:path",
		"h:22:p", "h:0:p", "h:99999:p", "h:123456:p", "h:22:", "h:22:\\p",
		"h:007/bond", "h::p", "h:2a:p",
		"h:\\p", "h:p\nq", "h:p\n", "h:\np", "h:\n", "h:\\", "h:p\\q",
		"h:\x00", "h:\xc3\xa9\n", "[a]b",
		"[fe80::1]:repo.git", "git@[fe80::1]:repo.git", "[fe80::1]:22:repo.git",
		"[a:b]:c", "[a:b]:\\c", "[a]:c", "[a]:", "[]:p", "[:p", "[a:c",
		"[a]x:c", "[a b]:c", "[a]::c", "a@[b]:c", "[a@b]:c", "[[a]:c",
		"[x@y]:a@[b", "a@b@[c]:d", "user@[a@b]:repo", "host:path@other:repo",
		"[myhost:123]:src", "user@[myhost:123]:src", "[fe80:1]:repo",
		"h:\xc3\xa9p", "h:\xc3\xa9\n",
		"git@github.com:james/bond", "git@github.com:22:james/bond",
		"git@github.com:22:007/bond", "git@github.com:_james/bond.git",
		"git@[fe80::1]:james/bond",
		"user@host.example.com:path/to/repo.git",
		"/abs/path/with:colon/file", "./relative:path", "sub/dir:foo",
		"C:foo", "C:/path/to/repo", "C:\\path\\to\\repo", "d:relative",
		"/foo.git", "foo.git", "file:///foo.git", "file://C:/path/to/repo",
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, endpoint string) {
		if got, want := MatchesScheme(endpoint), oracleScheme.Match([]byte(endpoint)); got != want {
			t.Fatalf("MatchesScheme(%q) = %v, regexp says %v", endpoint, got, want)
		}

		user, host, path, ok := matchScpLike(endpoint)
		m := oracleSCPComponents(endpoint)
		if ok != (m != nil) {
			t.Fatalf("matchScpLike(%q) ok = %v, regexp says %v", endpoint, ok, m != nil)
		}
		if !ok {
			return
		}
		if user != m[1] || host != m[2] || path != m[3] {
			t.Fatalf("matchScpLike(%q) = (user=%q host=%q path=%q), regexp = (user=%q host=%q path=%q)",
				endpoint, user, host, path, m[1], m[2], m[3])
		}
	})
}
