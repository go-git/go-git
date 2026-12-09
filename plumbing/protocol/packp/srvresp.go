package packp

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/format/pktline"
	"github.com/go-git/go-git/v6/utils/ioutil"
)

const ackLineLen = 44

// ServerResponse object acknowledgement from upload-pack service
type ServerResponse struct {
	ACKs []ACK
}

// ACKStatus represents the status of an object acknowledgement.
type ACKStatus byte

// String returns the string representation of the ACKStatus.
func (s ACKStatus) String() string {
	switch s {
	case ACKContinue:
		return "continue"
	case ACKCommon:
		return "common"
	case ACKReady:
		return "ready"
	}

	return ""
}

// ACKStatus values
const (
	ACKContinue ACKStatus = iota + 1
	ACKCommon
	ACKReady
)

// ACK represents an object acknowledgement. A status can be zero when the
// response doesn't support multi_ack and multi_ack_detailed capabilities.
type ACK struct {
	Hash   plumbing.Hash
	Status ACKStatus
}

// Decode decodes one answer into the struct: the acknowledgements up to and
// including the first NAK or the first acknowledgement without a status.
//
// A server that was asked for neither multi_ack nor multi_ack_detailed may
// send several acknowledgements without a status in a row. Decode leaves all
// but the first unread; DecodeUntilPack reads them.
//
// An answer that ends before its NAK or its acknowledgement without a status
// was cut short, and Decode reports io.ErrUnexpectedEOF. gitprotocol-pack
// has the server answer every round with a NAK or an acknowledgement.
func (r *ServerResponse) Decode(reader io.Reader) error {
	s := pktline.NewScanner(reader)
	for s.Scan() {
		if err := r.decodeLine(s.Bytes()); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}

	if err := s.Err(); err != nil {
		return err
	}
	return io.ErrUnexpectedEOF
}

// DecodeUntilPack decodes every ACK and NAK line that reader holds next, and
// leaves whatever follows them unread: the pack, the first packet of a
// sideband, or nothing at the end of a response.
//
// It is meant for the place where Decode cannot tell how much to read. A
// server that was asked for neither multi_ack nor multi_ack_detailed sends
// an acknowledgement without a status for the first have it shares, and git
// upload-pack was seen to send more of them, with nothing to mark the last,
// for further haves that the first one reaches. Only what comes after them
// shows that they have ended, which takes a look ahead.
//
// DecodeUntilPack waits for the bytes after the last line. Call it only where
// they are certain to come: after "done", or on a response that ends.
func (r *ServerResponse) DecodeUntilPack(reader ioutil.ReadPeeker) error {
	for {
		// A pack starts with "PACK" and a sideband packet with the number of
		// its band after the length, so neither is taken for a line here.
		head, err := reader.Peek(pktline.LenSize + len(ack))
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if kind := head[pktline.LenSize:]; !bytes.Equal(kind, ack) && !bytes.Equal(kind, nak) {
			return nil
		}

		_, line, err := pktline.ReadLine(reader)
		if err != nil {
			return err
		}
		// decodeLine reports with io.EOF that Decode would stop at this line.
		if err := r.decodeLine(line); err != nil && !errors.Is(err, io.EOF) {
			return err
		}
	}
}

func (r *ServerResponse) decodeLine(line []byte) error {
	if len(line) == 0 {
		return fmt.Errorf("unexpected flush")
	}

	if len(line) >= 3 {
		if bytes.Equal(line[0:3], ack) {
			return r.decodeACKLine(line)
		}

		if bytes.Equal(line[0:3], nak) {
			return io.EOF
		}
	}

	return fmt.Errorf("unexpected content %q", string(line))
}

func (r *ServerResponse) decodeACKLine(line []byte) (err error) {
	parts := bytes.Split(line, []byte(" "))
	if len(line) < ackLineLen || len(parts) < 2 {
		return fmt.Errorf("malformed ACK %q", line)
	}

	var ack ACK
	hash, ok := parseFullHash(string(bytes.TrimSuffix(parts[1], []byte("\n"))))
	if !ok {
		return fmt.Errorf("malformed ACK %q", line)
	}
	ack.Hash = hash
	err = io.EOF

	if len(parts) > 2 {
		err = nil
		switch status := strings.TrimSpace(string(parts[2])); status {
		case "continue":
			ack.Status = ACKContinue
		case "common":
			ack.Status = ACKCommon
		case "ready":
			ack.Status = ACKReady
		}
	}

	r.ACKs = append(r.ACKs, ack)
	return err
}

// Encode encodes the ServerResponse into a writer.
func (r *ServerResponse) Encode(w io.Writer) error {
	return encodeServerResponse(w, r.ACKs)
}

// encodeServerResponse encodes the ServerResponse into a writer.
func encodeServerResponse(w io.Writer, acks []ACK) error {
	if len(acks) == 0 {
		_, err := pktline.WriteString(w, string(nak)+"\n")
		return err
	}

	var multiAck bool
	for _, a := range acks {
		var err error
		if a.Status > 0 {
			_, err = pktline.Writef(w, "%s %s %s\n", ack, a.Hash, a.Status)
			if !multiAck {
				multiAck = true
			}
		} else {
			_, err = pktline.Writef(w, "%s %s\n", ack, acks[0].Hash)
		}
		if err != nil {
			return err
		}

		if !multiAck {
			break
		}
	}

	return nil
}
