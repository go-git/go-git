package ssh

import (
	"context"
	"io"
	"net"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gliderlabs/ssh"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v6/plumbing/format/pktline"
	"github.com/go-git/go-git/v6/plumbing/transport"
)

type countingConn struct {
	net.Conn
	read, written atomic.Int64
}

func (c *countingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.read.Add(int64(n))
	return n, err
}

func (c *countingConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.written.Add(int64(n))
	return n, err
}

// TestSSHTransport_SmallReadsSendFewWindowUpdates reads many short pkt-lines
// that have already arrived, and checks how much the client sends meanwhile.
func TestSSHTransport_SmallReadsSendFewWindowUpdates(t *testing.T) {
	t.Parallel()

	const lines = 20000
	line := strings.Repeat("a", 50)
	// Smaller than the SSH channel window, so all of it arrives before any read.
	const total = lines * (pktline.LenSize + 50)

	addr := startSSHServer(t, func(s *ssh.Server) error {
		s.Handler = func(sess ssh.Session) {
			for range lines {
				if _, err := pktline.WriteString(sess, line); err != nil {
					return
				}
			}
			_, _ = io.Copy(io.Discard, sess)
		}
		return nil
	})

	var wire *countingConn
	opts := sshClientOptions()
	opts.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		c, err := (&net.Dialer{}).DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		wire = &countingConn{Conn: c}
		return wire, nil
	}

	conn, err := NewTransport(opts).Connect(context.Background(), &transport.Request{
		URL:     &url.URL{Scheme: "ssh", User: url.User("git"), Host: formatSSHHost(addr), Path: "/repo.git"},
		Command: transport.UploadPackService,
	})
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	require.Eventually(t, func() bool { return wire.read.Load() >= total }, 10*time.Second, time.Millisecond)

	before := wire.written.Load()
	s := pktline.NewScanner(conn.Reader())
	for range lines {
		require.True(t, s.Scan(), s.Err())
		require.Equal(t, line, s.Text())
	}
	assert.Less(t, wire.written.Load()-before, int64(16*1024))
}
