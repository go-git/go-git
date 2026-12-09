package packp

import (
	"bytes"
	"fmt"
	"io"
	"strings"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/format/pktline"
)

// UploadHaves is a message to signal the references that a client has in a
// upload-pack. Done is true when the client has sent a "done" message.
// Otherwise, it means that the client has more haves to send and this request
// was completed with a flush.
type UploadHaves struct {
	Haves []plumbing.Hash
	Done  bool
}

// Encode encodes the UploadHaves into the Writer. It writes the haves in
// their order, each only once, and leaves out the zero object ID, which
// names no object. git sends its haves newest first rather than sorted, so
// their order carries meaning.
func (u *UploadHaves) Encode(w io.Writer) error {
	written := make(map[plumbing.Hash]struct{}, len(u.Haves))
	for _, have := range u.Haves {
		if have.IsZero() {
			continue
		}
		if _, ok := written[have]; ok {
			continue
		}
		written[have] = struct{}{}

		if _, err := pktline.Writef(w, "have %s\n", have); err != nil {
			return fmt.Errorf("sending haves for %q: %w", have, err)
		}
	}

	if u.Done {
		if _, err := pktline.Writeln(w, "done"); err != nil {
			return fmt.Errorf("sending done: %w", err)
		}
	} else {
		if err := pktline.WriteFlush(w); err != nil {
			return fmt.Errorf("sending flush-pkt: %w", err)
		}
	}
	return nil
}

// Decode decodes the UploadHaves from the Reader.
func (u *UploadHaves) Decode(r io.Reader) error {
	u.Haves = make([]plumbing.Hash, 0)

	s := pktline.NewScanner(r)
	for s.Scan() {
		if s.Len() == pktline.Flush {
			break
		}

		line := s.Bytes()
		if bytes.HasPrefix(line, []byte("done")) {
			u.Done = true
			break
		}

		if !bytes.HasPrefix(line, []byte("have ")) {
			return fmt.Errorf("invalid have line: %q", line)
		}

		have := plumbing.NewHash(strings.TrimSpace(string(line[5:])))
		u.Haves = append(u.Haves, have)
	}

	if err := s.Err(); err != nil {
		return fmt.Errorf("decoding haves: %w", err)
	}

	return nil
}
