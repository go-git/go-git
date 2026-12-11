package packp

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/suite"

	"github.com/go-git/go-git/v6/plumbing"
)

type ServerResponseSuite struct {
	suite.Suite
}

func TestServerResponseSuite(t *testing.T) {
	t.Parallel()
	suite.Run(t, new(ServerResponseSuite))
}

func (s *ServerResponseSuite) TestDecodeNAK() {
	raw := "0008NAK\n"

	sr := &ServerResponse{}
	err := sr.Decode(bytes.NewBufferString(raw))
	s.NoError(err)

	s.Len(sr.ACKs, 0)
}

func (s *ServerResponseSuite) TestDecodeNewLine() {
	raw := "\n"

	sr := &ServerResponse{}
	err := sr.Decode(bytes.NewBufferString(raw))
	s.NotNil(err)
	s.Regexp(regexp.MustCompile("invalid pkt-len found.*"), err.Error())
}

// An answer that ends before its NAK or its final acknowledgement was cut
// short.
func (s *ServerResponseSuite) TestDecodeEmpty() {
	raw := ""

	sr := &ServerResponse{}
	err := sr.Decode(bytes.NewBufferString(raw))
	s.ErrorIs(err, io.ErrUnexpectedEOF)
}

func (s *ServerResponseSuite) TestDecodeEndsBeforeNAK() {
	raw := "003aACK 1111111111111111111111111111111111111111 continue\n"

	sr := &ServerResponse{}
	err := sr.Decode(bytes.NewBufferString(raw))
	s.ErrorIs(err, io.ErrUnexpectedEOF)
}

func (s *ServerResponseSuite) TestDecodeEndsInsidePacket() {
	for _, raw := range []string{
		"003aACK 1111111111111111111111111111111111111111 continue\n00",
		"003aACK 1111111111111111111111111111111111111111 continue\n0008",
		"003aACK 1111111111111111111111111111111111111111 continue\n0008NA",
	} {
		sr := &ServerResponse{}
		err := sr.Decode(bytes.NewBufferString(raw))
		s.ErrorIs(err, io.ErrUnexpectedEOF, "raw = %q", raw)
	}
}

func (s *ServerResponseSuite) TestDecodeMalformedHash() {
	raw := "0038ACK 6ecf0ef2c2dffb796033e5a02219af86ec6584zz common\n"

	sr := &ServerResponse{}
	err := sr.Decode(bytes.NewBufferString(raw))
	s.ErrorContains(err, "malformed ACK")
}

func (s *ServerResponseSuite) TestDecodeSHA256ACK() {
	const id = "8c8b1a4e2a1f6c0e9f5d2b7a3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d5e6f"
	raw := fmt.Sprintf("%04xACK %s common\n0008NAK\n", 4+len("ACK  common\n")+len(id), id)

	sr := &ServerResponse{}
	s.Require().NoError(sr.Decode(bytes.NewBufferString(raw)))
	s.Require().Len(sr.ACKs, 1)
	want, ok := plumbing.FromHex(id)
	s.Require().True(ok)
	s.Equal(want, sr.ACKs[0].Hash)
	s.Equal(ACKCommon, sr.ACKs[0].Status)
}

func (s *ServerResponseSuite) TestDecodePartial() {
	raw := "000600\n"

	sr := &ServerResponse{}
	err := sr.Decode(bytes.NewBufferString(raw))
	s.NotNil(err)
	s.Equal(fmt.Sprintf("unexpected content %q", "00"), err.Error())
}

func (s *ServerResponseSuite) TestDecodeACK() {
	raw := "0031ACK 6ecf0ef2c2dffb796033e5a02219af86ec6584e5\n"

	sr := &ServerResponse{}
	err := sr.Decode(bytes.NewBufferString(raw))
	s.NoError(err)

	s.Len(sr.ACKs, 1)
	s.Equal(plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5"), sr.ACKs[0].Hash)
}

func (s *ServerResponseSuite) TestDecodeMultipleACK() {
	raw := "" +
		"003aACK 1111111111111111111111111111111111111111 continue\n" +
		"0031ACK 6ecf0ef2c2dffb796033e5a02219af86ec6584e5\n" +
		"00080PACK\n"

	sr := &ServerResponse{}
	err := sr.Decode(bytes.NewBufferString(raw))
	s.NoError(err)

	s.Require().Len(sr.ACKs, 2)
	s.Equal(plumbing.NewHash("1111111111111111111111111111111111111111"), sr.ACKs[0].Hash)
	s.Equal(plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5"), sr.ACKs[1].Hash)
}

func (s *ServerResponseSuite) TestDecodeMultipleACKWithSideband() {
	raw := "" +
		"003aACK 1111111111111111111111111111111111111111 continue\n" +
		"0031ACK 6ecf0ef2c2dffb796033e5a02219af86ec6584e5\n" +
		"00080aaaa\n"

	sr := &ServerResponse{}
	err := sr.Decode(bytes.NewBufferString(raw))
	s.NoError(err)

	s.Require().Len(sr.ACKs, 2)
	s.Equal(plumbing.NewHash("1111111111111111111111111111111111111111"), sr.ACKs[0].Hash)
	s.Equal(plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5"), sr.ACKs[1].Hash)
}

func (s *ServerResponseSuite) TestDecodeMalformed() {
	raw := "0029ACK 6ecf0ef2c2dffb796033e5a02219af86ec6584e\n"

	sr := &ServerResponse{}
	err := sr.Decode(bytes.NewBufferString(raw))
	s.NotNil(err)
}

func (s *ServerResponseSuite) TestDecodeMultiACK() {
	raw := "" +
		"003aACK 1111111111111111111111111111111111111111 continue\n" +
		"0031ACK 6ecf0ef2c2dffb796033e5a02219af86ec6584e5\n" +
		"00080PACK\n"

	sr := &ServerResponse{}
	err := sr.Decode(strings.NewReader(raw))
	s.NoError(err)

	s.Require().Len(sr.ACKs, 2)
	s.Equal(plumbing.NewHash("1111111111111111111111111111111111111111"), sr.ACKs[0].Hash)
	s.Equal(plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e5"), sr.ACKs[1].Hash)
}

// The lines git upload-pack 2.54.0 sends ahead of a pack to a client that
// asked for neither multi_ack nor multi_ack_detailed, and what can follow
// them. Every ACK and NAK line is decoded and nothing after them is touched.
func (s *ServerResponseSuite) TestDecodeUntilPack() {
	const (
		first  = "6ecf0ef2c2dffb796033e5a02219af86ec6584e5"
		second = "1111111111111111111111111111111111111111"
		third  = "2222222222222222222222222222222222222222"

		pack     = "PACK\x00\x00\x00\x02\x00\x00\x00\x00 and the rest of a pack"
		sideband = "0011\x01PACK\x00\x00\x00\x02\x00\x00\x00\x00"
	)
	plain := func(hash string) ACK { return ACK{Hash: plumbing.NewHash(hash)} }

	tests := []struct {
		name  string
		lines string
		rest  string
		acks  []ACK
	}{
		{"one acknowledgement, then the pack", "0031ACK " + first + "\n", pack, []ACK{plain(first)}},
		{
			"an acknowledgement for each have the first one reaches",
			"0031ACK " + first + "\n0031ACK " + second + "\n0031ACK " + third + "\n",
			pack,
			[]ACK{plain(first), plain(second), plain(third)},
		},
		{
			"acknowledgements, then a sideband packet",
			"0031ACK " + first + "\n0031ACK " + second + "\n",
			sideband,
			[]ACK{plain(first), plain(second)},
		},
		{"nothing in common", "0008NAK\n", pack, nil},
		{
			"rounds answered with NAK before the acknowledgements",
			"0008NAK\n0008NAK\n0031ACK " + first + "\n0031ACK " + second + "\n",
			pack,
			[]ACK{plain(first), plain(second)},
		},
		{
			"acknowledgements at the end of a response without a pack",
			"0031ACK " + first + "\n0031ACK " + second + "\n",
			"",
			[]ACK{plain(first), plain(second)},
		},
		{
			"acknowledgements with a status before the last one",
			"0038ACK " + second + " common\n0008NAK\n0031ACK " + second + "\n",
			pack,
			[]ACK{{Hash: plumbing.NewHash(second), Status: ACKCommon}, plain(second)},
		},
		{"the pack at once", "", pack, nil},
		{"a sideband packet at once", "", sideband, nil},
		{"nothing at all", "", "", nil},
	}

	for _, tc := range tests {
		s.Run(tc.name, func() {
			reader := bufio.NewReader(strings.NewReader(tc.lines + tc.rest))

			sr := &ServerResponse{}
			s.Require().NoError(sr.DecodeUntilPack(reader))
			s.Equal(tc.acks, sr.ACKs)

			rest, err := io.ReadAll(reader)
			s.Require().NoError(err)
			s.Equal(tc.rest, string(rest))
		})
	}
}

func (s *ServerResponseSuite) TestDecodeUntilPackMalformed() {
	raw := "0031ACK 6ecf0ef2c2dffb796033e5a02219af86ec6584e5\n" +
		"0029ACK 6ecf0ef2c2dffb796033e5a02219af86ec6584e\n"

	sr := &ServerResponse{}
	err := sr.DecodeUntilPack(bufio.NewReader(strings.NewReader(raw)))
	s.ErrorContains(err, "malformed ACK")
}

/*
func (s *ServerResponseSuite) TestEncodeEmpty() {
	haves := make(chan UploadPackCommand)
	go func() {
		haves <- UploadPackCommand{
			Acks: []UploadPackRequestAck{},
			Done: true,
		}
		close(haves)
	}()
	sr := &ServerResponse{req: &UploadPackRequest{UploadPackCommands: haves, UploadRequest: UploadRequest{Capabilities: &capability.List{}}}}
	b := bytes.NewBuffer(nil)
	err := sr.Encode(b)
	s.NoError(err)

	s.Equal("0008NAK\n", b.String())
}

func (s *ServerResponseSuite) TestEncodeSingleAck() {
	haves := make(chan UploadPackCommand)
	go func() {
		haves <- UploadPackCommand{
			Acks: []UploadPackRequestAck{
				{Hash: plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e1")},
				{Hash: plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e2")},
				{Hash: plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e3"), IsCommon: true},
			},
		}
		close(haves)
	}()
	sr := &ServerResponse{req: &UploadPackRequest{UploadPackCommands: haves, UploadRequest: UploadRequest{Capabilities: &capability.List{}}}}
	b := bytes.NewBuffer(nil)
	err := sr.Encode(b)
	s.NoError(err)

	s.Equal("0031ACK 6ecf0ef2c2dffb796033e5a02219af86ec6584e3\n", b.String())
}

func (s *ServerResponseSuite) TestEncodeSingleAckDone() {
	haves := make(chan UploadPackCommand)
	go func() {
		haves <- UploadPackCommand{
			Acks: []UploadPackRequestAck{
				{Hash: plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e1")},
				{Hash: plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e2")},
				{Hash: plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e3"), IsCommon: true},
			},
			Done: true,
		}
		close(haves)
	}()
	sr := &ServerResponse{req: &UploadPackRequest{UploadPackCommands: haves, UploadRequest: UploadRequest{Capabilities: &capability.List{}}}}
	b := bytes.NewBuffer(nil)
	err := sr.Encode(b)
	s.NoError(err)

	s.Equal("0031ACK 6ecf0ef2c2dffb796033e5a02219af86ec6584e3\n", b.String())
}

func (s *ServerResponseSuite) TestEncodeMutiAck() {
	haves := make(chan UploadPackCommand)
	go func() {
		haves <- UploadPackCommand{
			Acks: []UploadPackRequestAck{
				{Hash: plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e1")},
				{Hash: plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e2"), IsCommon: true, IsReady: true},
				{Hash: plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e3")},
			},
		}
		haves <- UploadPackCommand{
			Acks: []UploadPackRequestAck{},
			Done: true,
		}
		close(haves)
	}()
	capabilities := &capability.List{}
	capabilities.Add(capability.MultiACK)
	sr := &ServerResponse{req: &UploadPackRequest{UploadPackCommands: haves, UploadRequest: UploadRequest{Capabilities: capabilities}}}
	b := bytes.NewBuffer(nil)
	err := sr.Encode(b)
	s.NoError(err)

	lines := strings.Split(b.String(), "\n")
	s.Len(lines, 5)
	s.Equal("003aACK 6ecf0ef2c2dffb796033e5a02219af86ec6584e2 continue", lines[0])
	s.Equal("003aACK 6ecf0ef2c2dffb796033e5a02219af86ec6584e3 continue", lines[1])
	s.Equal("0008NAK", lines[2])
	s.Equal("0031ACK 6ecf0ef2c2dffb796033e5a02219af86ec6584e3", lines[3])
	s.Equal("", lines[4])
}

func (s *ServerResponseSuite) TestEncodeMutiAckOnlyOneNak() {
	haves := make(chan UploadPackCommand)
	go func() {
		haves <- UploadPackCommand{
			Acks: []UploadPackRequestAck{}, // no common hash
			Done: true,
		}
		close(haves)
	}()
	capabilities := &capability.List{}
	capabilities.Add(capability.MultiACK)
	sr := &ServerResponse{req: &UploadPackRequest{UploadPackCommands: haves, UploadRequest: UploadRequest{Capabilities: capabilities}}}
	b := bytes.NewBuffer(nil)
	err := sr.Encode(b)
	s.NoError(err)

	lines := strings.Split(b.String(), "\n")
	s.Len(lines, 2)
	s.Equal("0008NAK", lines[0])
	s.Equal("", lines[1])
}

func (s *ServerResponseSuite) TestEncodeMutiAckDetailed() {
	haves := make(chan UploadPackCommand)
	go func() {
		haves <- UploadPackCommand{
			Acks: []UploadPackRequestAck{
				{Hash: plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e1")},
				{Hash: plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e2"), IsCommon: true, IsReady: true},
				{Hash: plumbing.NewHash("6ecf0ef2c2dffb796033e5a02219af86ec6584e3"), IsCommon: true},
			},
		}
		haves <- UploadPackCommand{
			Acks: []UploadPackRequestAck{},
			Done: true,
		}
		close(haves)
	}()
	capabilities := &capability.List{}
	capabilities.Add(capability.MultiACKDetailed)
	sr := &ServerResponse{req: &UploadPackRequest{UploadPackCommands: haves, UploadRequest: UploadRequest{Capabilities: capabilities}}}
	b := bytes.NewBuffer(nil)
	err := sr.Encode(b)
	s.NoError(err)

	lines := strings.Split(b.String(), "\n")
	s.Len(lines, 5)
	s.Equal("0037ACK 6ecf0ef2c2dffb796033e5a02219af86ec6584e2 ready", lines[0])
	s.Equal("0038ACK 6ecf0ef2c2dffb796033e5a02219af86ec6584e3 common", lines[1])
	s.Equal("0008NAK", lines[2])
	s.Equal("0031ACK 6ecf0ef2c2dffb796033e5a02219af86ec6584e3", lines[3])
	s.Equal("", lines[4])
}
*/
