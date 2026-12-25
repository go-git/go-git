package packp

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/go-git/go-git/v6/plumbing/format/config"
	"github.com/go-git/go-git/v6/plumbing/format/pktline"
	"github.com/go-git/go-git/v6/plumbing/protocol/capability"
)

// EncodeListV2 writes capabilities in v2 format: one capability per pkt-line.
// Each capability is written as "key\n" or "key=value\n" or "key=v1 v2\n". The
// caller is responsible for writing the terminating packet (flush-pkt or
// delim-pkt) after the last capability.
func EncodeListV2(w io.Writer, l *capability.List) error {
	return encodeListV2(w, l, false)
}

// encodeListV2 implements EncodeListV2. With request true, each value is
// written on a line of its own, as a command request repeats a capability
// such as server-option once per value.
func encodeListV2(w io.Writer, l *capability.List, request bool) error {
	for _, key := range l.All() {
		values := l.Get(key)
		switch {
		case len(values) == 0:
			if _, err := pktline.Writef(w, "%s\n", key); err != nil {
				return err
			}
		case request:
			for _, v := range values {
				if _, err := pktline.Writef(w, "%s=%s\n", key, v); err != nil {
					return err
				}
			}
		default:
			if _, err := pktline.Writef(w, "%s=%s\n", key, strings.Join(values, " ")); err != nil {
				return err
			}
		}
	}
	return nil
}

// DecodeListV2 reads capabilities in v2 format from a pkt-line stream. It
// reads pkt-lines until flush-pkt, delim-pkt, or EOF, appending each parsed
// capability to the list. It returns the terminating packet length
// (pktline.Flush, pktline.Delim, or pktline.ResponseEnd) so the caller knows
// what terminated the capability list. Values are split on spaces, as in a
// server's advertisement such as fetch=shallow filter.
func DecodeListV2(r io.Reader, l *capability.List) (int, error) {
	return decodeListV2(r, l, false)
}

// decodeListV2 implements DecodeListV2. With request true, it reads a command
// request's capability lines as Git does: each value is kept whole,
// even when empty, and every object-format line must name a supported format.
func decodeListV2(r io.Reader, l *capability.List, request bool) (int, error) {
	sawPkt := false
	for {
		length, line, err := pktline.ReadLine(r)
		if err != nil {
			if errors.Is(err, io.EOF) {
				// A stream with no pkt-lines at all is an empty list; one
				// that ends after pkt-lines without a flush-pkt is cut off.
				if sawPkt {
					return 0, io.ErrUnexpectedEOF
				}
				return pktline.Flush, nil
			}
			return 0, err
		}
		sawPkt = true

		if length == pktline.Flush || length == pktline.Delim || length == pktline.ResponseEnd {
			return length, nil
		}

		line = bytes.TrimSuffix(line, []byte("\n"))
		if len(line) == 0 {
			continue
		}

		key, value, hasValue := strings.Cut(string(line), "=")
		if request && key == capability.ObjectFormat {
			if err := checkObjectFormatValue(value, hasValue); err != nil {
				return 0, err
			}
		}
		switch {
		case !hasValue:
			l.Add(key)
		case request:
			l.Add(key, value)
		default:
			for v := range strings.SplitSeq(value, " ") {
				if v != "" {
					l.Add(key, v)
				}
			}
		}
	}
}

// checkObjectFormatValue refuses an object-format capability that names no
// format or one that is not supported.
func checkObjectFormatValue(value string, hasValue bool) error {
	if !hasValue {
		return fmt.Errorf("%w: object-format requires a value", config.ErrObjectFormatMismatch)
	}
	switch config.ObjectFormat(value) {
	case config.SHA1, config.SHA256:
		return nil
	default:
		return fmt.Errorf("%w: object format %q is not supported", config.ErrObjectFormatMismatch, value)
	}
}
