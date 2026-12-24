package packp

import (
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/format/pktline"
)

// LsRefsArgs represents the arguments for the v2 ls-refs command.
// It is encoded as the command-specific arguments and a flush-pkt in a v2
// command request.
type LsRefsArgs struct {
	Peel        bool
	Symrefs     bool
	Unborn      bool
	RefPrefixes []string
}

// Encode writes the ls-refs arguments to a writer. Each argument is
// written as a separate pkt-line. The caller is responsible for writing
// the delim-pkt before and the flush-pkt after these arguments.
func (r *LsRefsArgs) Encode(w io.Writer) error {
	// Validate every ref-prefix before writing anything, so an invalid prefix
	// can never leave a partially-written arguments section on the stream
	// (Encode is all-or-nothing on a validation error).
	for _, p := range r.RefPrefixes {
		if err := validateRefPrefix(p); err != nil {
			return err
		}
	}

	if r.Peel {
		if _, err := pktline.WriteString(w, "peel\n"); err != nil {
			return err
		}
	}
	if r.Symrefs {
		if _, err := pktline.WriteString(w, "symrefs\n"); err != nil {
			return err
		}
	}
	if r.Unborn {
		if _, err := pktline.WriteString(w, "unborn\n"); err != nil {
			return err
		}
	}
	for _, p := range r.RefPrefixes {
		if _, err := pktline.Writef(w, "ref-prefix %s\n", p); err != nil {
			return err
		}
	}
	return nil
}

// validateRefPrefix rejects a ref-prefix that cannot be safely framed as a
// "ref-prefix <p>" pkt-line. An empty prefix would emit a stray "ref-prefix "
// argument, and whitespace or control bytes (notably LF and NUL) would break
// the pkt-line framing or let a caller inject extra lines. No valid Git
// reference contains such characters, so this only rejects malformed input.
func validateRefPrefix(p string) error {
	if p == "" {
		return fmt.Errorf("invalid ref-prefix: empty")
	}
	for _, c := range p {
		if c == 0 || unicode.IsControl(c) || unicode.IsSpace(c) {
			return fmt.Errorf("invalid ref-prefix %q: contains whitespace or control character", p)
		}
	}
	return nil
}

// tooManyRefPrefixes mirrors ls-refs.c TOO_MANY_PREFIXES: past this many
// ref-prefix arguments, upstream clears the list and advertises every ref, both
// to bound memory and because prefix filtering stops paying off.
const tooManyRefPrefixes = 65536

// Decode reads ls-refs arguments from a reader until a flush-pkt is encountered.
func (r *LsRefsArgs) Decode(rd io.Reader) error {
	tooMany := false
	for {
		l, pkt, err := pktline.ReadLine(rd)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}

		if l == pktline.Flush {
			return nil
		}

		line := strings.TrimSuffix(string(pkt), "\n")

		if len(line) == 0 {
			continue
		}

		switch {
		case line == "peel":
			r.Peel = true
		case line == "symrefs":
			r.Symrefs = true
		case line == "unborn":
			r.Unborn = true
		case strings.HasPrefix(line, "ref-prefix "):
			if tooMany {
				continue
			}
			r.RefPrefixes = append(r.RefPrefixes, line[len("ref-prefix "):])
			if len(r.RefPrefixes) >= tooManyRefPrefixes {
				// Too many prefixes: drop them and advertise every ref, as
				// upstream ls-refs.c does, instead of growing without bound.
				r.RefPrefixes = nil
				tooMany = true
			}
		}
	}
}

// LsRefsOutput represents the server response to an ls-refs command.
//
// Each ref line has the format:
//
//	<oid> SP <refname> [SP symref-target:<target>] [SP peeled:<oid>]
//
// or for unborn refs:
//
//	unborn SP <refname> SP symref-target:<target>
//
// The response ends with a flush-pkt. For HTTP, response-end (0002) is
// consumed by the transport layer and not seen by Decode.
type LsRefsOutput struct {
	References []*plumbing.Reference
	// UnbornHead is the symref target of HEAD when the server reported HEAD
	// as unborn. References still holds HEAD as a single symbolic reference
	// to it. It tells an unborn HEAD apart from a HEAD whose target a
	// ref-prefix left out, since both decode to the same symbolic reference.
	UnbornHead plumbing.ReferenceName
}

// Encode writes the ls-refs response lines as pkt-lines following the v2
// grammar: "<oid> SP <refname> [SP symref-target:<target>] [SP peeled:<oid>]",
// or "unborn SP <refname> SP symref-target:<target>" for an unborn HEAD. Peeled
// "^{}" entries are folded into their base ref's line as a peeled attribute, and
// a symbolic ref carries the resolved oid of its target when present. The caller
// is responsible for writing the flush-pkt after these lines.
func (r *LsRefsOutput) Encode(w io.Writer) error {
	hashByName := make(map[string]plumbing.Hash, len(r.References))
	for _, ref := range r.References {
		if ref.Type() == plumbing.HashReference {
			hashByName[ref.Name().String()] = ref.Hash()
		}
	}

	for _, ref := range r.References {
		name := ref.Name().String()

		// Peeled entries are folded into their base ref's line below.
		if ref.Name().IsPeeled() {
			continue
		}

		if ref.Type() == plumbing.SymbolicReference {
			oid := "unborn"
			if h, ok := hashByName[ref.Target().String()]; ok && !h.IsZero() {
				oid = h.String()
			}
			if _, err := pktline.Writef(w, "%s %s symref-target:%s\n", oid, name, ref.Target()); err != nil {
				return err
			}
			continue
		}

		line := fmt.Sprintf("%s %s", ref.Hash(), name)
		if peeled, ok := hashByName[name+"^{}"]; ok {
			line += " peeled:" + peeled.String()
		}
		if _, err := pktline.Writef(w, "%s\n", line); err != nil {
			return err
		}
	}

	return nil
}

// Decode reads ref lines until a flush-pkt or response-end pkt.
func (r *LsRefsOutput) Decode(rd io.Reader) error {
	unbornAt := -1
	sawPkt := false
	for {
		l, pkt, err := pktline.ReadLine(rd)
		if err != nil {
			if errors.Is(err, io.EOF) {
				// A response with no pkt-lines at all is an empty advertisement;
				// a response that started and ended before the flush-pkt is cut off.
				if sawPkt {
					return io.ErrUnexpectedEOF
				}
				return nil
			}
			return err
		}
		sawPkt = true

		if l == pktline.Flush || l == pktline.ResponseEnd {
			return nil
		}

		line := strings.TrimSuffix(string(pkt), "\n")

		if len(line) == 0 {
			continue
		}

		refs, unbornHead, err := parseLsRefsLine(line)
		if err != nil {
			return err
		}
		if unbornHead != "" {
			r.UnbornHead = unbornHead
			// A repeated unborn HEAD replaces the earlier one, since upstream
			// keeps the last target (connect.c process_ref_v2). Keeping a
			// single entry lets callers discount it from References.
			if unbornAt >= 0 {
				r.References[unbornAt] = refs[0]
				continue
			}
			unbornAt = len(r.References)
		}
		r.References = append(r.References, refs...)
	}
}

// maxQuotedLen limits how much of a malformed field an error quotes back.
// Quoting expands a byte up to fourfold, so quoting a whole line would let
// one line produce an error several times its size. Quoting also walks the
// input rune by rune, which libFuzzer builds instrument with a copy of the
// remaining input per rune, so an unbounded line makes it quadratic there.
const maxQuotedLen = 64

// quoteBounded returns s quoted for an error message, truncated to
// maxQuotedLen bytes.
func quoteBounded(s string) string {
	if len(s) <= maxQuotedLen {
		return strconv.Quote(s)
	}
	return strconv.Quote(s[:maxQuotedLen]) + "..."
}

// parseLsRefsLine parses a single ref line from ls-refs output.
// Format: <oid-or-unborn> SP <refname> [SP <attr>...] LF
// Returns one or two references (base + peeled if the peeled attribute is present),
// and the symref target of HEAD when the line reports HEAD as unborn.
//
// It follows upstream connect.c process_ref_v2, which ignores a ref with an
// invalid name and an invalid symref-target instead of failing the whole
// advertisement.
// See https://github.com/git/git/blob/f357b9c2c77eae1a1d37dfa44c1dda53f532a82a/connect.c#L393-L490.
func parseLsRefsLine(line string) (refs []*plumbing.Reference, unbornHead plumbing.ReferenceName, err error) {
	// Upstream splits on each single space, so a repeated space yields an empty
	// field: [oid-or-unborn, refname, attr1, attr2, ...]. Splitting on any
	// whitespace would instead cut a ref name at a non-ASCII space, which a
	// valid name may hold.
	parts := strings.Split(line, " ")
	if len(parts) < 2 {
		return nil, "", fmt.Errorf("malformed ref line: %s", quoteBounded(line))
	}

	oidStr := parts[0]
	refName := plumbing.ReferenceName(parts[1])
	attrs := parts[2:]

	// Only HEAD can be unborn, and upstream skips any other unborn line. For
	// HEAD it reads only the first symref-target and ignores the line when
	// that target is missing or invalid, so a clone falls back to its default
	// branch.
	if oidStr == "unborn" {
		if refName != plumbing.HEAD {
			return nil, "", nil
		}
		for _, attr := range attrs {
			target, ok := strings.CutPrefix(attr, "symref-target:")
			if !ok {
				continue
			}
			unbornHead = plumbing.ReferenceName(target)
			if !validSymrefTarget(unbornHead) {
				return nil, "", nil
			}
			return []*plumbing.Reference{plumbing.NewSymbolicReference(refName, unbornHead)}, unbornHead, nil
		}
		return nil, "", nil
	}

	hash, ok := parseFullHash(oidStr)
	if !ok {
		return nil, "", fmt.Errorf("malformed object id: %s", quoteBounded(oidStr))
	}

	// Upstream skips a ref with an invalid name before reading its attributes.
	if !validAdvertisedName(refName) {
		return nil, "", nil
	}

	var symrefTarget plumbing.ReferenceName
	var peeledHash plumbing.Hash
	hasPeeled := false

	for _, attr := range attrs {
		if target, ok := strings.CutPrefix(attr, "symref-target:"); ok {
			// Upstream ignores an invalid target and keeps any earlier valid
			// one, so a ref left without a target is reported by its object id.
			if t := plumbing.ReferenceName(target); validSymrefTarget(t) {
				symrefTarget = t
			}
		} else if p, ok := strings.CutPrefix(attr, "peeled:"); ok {
			h, ok := parseFullHash(p)
			if !ok {
				return nil, "", fmt.Errorf("malformed peeled hash: %s", quoteBounded(attr))
			}
			peeledHash = h
			hasPeeled = true
		}
	}

	if symrefTarget != "" {
		refs = append(refs, plumbing.NewSymbolicReference(refName, symrefTarget))
	} else {
		refs = append(refs, plumbing.NewHashReference(refName, hash))
	}

	// If "peeled:" attribute is present, add the peeled ref as a separate entry
	if hasPeeled {
		refs = append(refs, plumbing.NewHashReference(
			plumbing.ReferenceName(refName.String()+"^{}"),
			peeledHash,
		))
	}

	return refs, "", nil
}

// validAdvertisedName reports whether an advertised ref name passes upstream's
// check_refname_format(name, REFNAME_ALLOW_ONELEVEL). Validate has no
// one-level mode, so a one-level name is checked as the last component of a
// name under refs/, which applies the same component rules. "@" is the only
// whole-name rule that the prefix would hide.
func validAdvertisedName(name plumbing.ReferenceName) bool {
	if strings.Contains(string(name), "/") {
		return name.Validate() == nil
	}
	return name != "@" && plumbing.ReferenceName("refs/"+name).Validate() == nil
}

// validSymrefTarget reports whether a symref-target advertised by the remote is
// a valid reference name. Upstream checks it with check_refname_format(target,
// 0), which refuses one-level names, so HEAD is refused as well even though
// Validate admits it.
// See https://github.com/git/git/commit/8cb7e2e031978c59381adf086fd1c0ce1e3a7315.
func validSymrefTarget(target plumbing.ReferenceName) bool {
	return target != plumbing.HEAD && target.Validate() == nil
}

// parseFullHash strictly parses a full-length SHA-1 or SHA-256 object id in hex
// form. Object ids on the wire are always full length, so it rejects anything
// that is not exactly an object-id length, refusing malformed input.
func parseFullHash(s string) (plumbing.Hash, bool) {
	if !plumbing.IsHash(s) {
		return plumbing.ZeroHash, false
	}
	return plumbing.FromHex(s)
}
