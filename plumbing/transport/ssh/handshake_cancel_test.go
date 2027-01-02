package ssh

import (
	"context"
	"io"
	"net"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	stdssh "golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/testdata"

	"github.com/go-git/go-git/v6/plumbing/transport"
)

func TestSSHTransport_HandshakeCancelDuringKeyExchange(t *testing.T) {
	t.Parallel()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	accepted := make(chan struct{})
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		close(accepted)
		_, _ = io.Copy(io.Discard, conn)
	}()

	tr := NewTransport(sshClientOptions())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errc := make(chan error, 1)
	go func() {
		_, err := tr.Handshake(ctx, &transport.Request{
			URL: &url.URL{
				Scheme: "ssh",
				User:   url.User("git"),
				Host:   ln.Addr().String(),
				Path:   "/repo.git",
			},
			Command: transport.UploadPackService,
		})
		errc <- err
	}()

	select {
	case <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("server did not accept the connection")
	}
	time.Sleep(20 * time.Millisecond)
	cancel()

	select {
	case err := <-errc:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("Handshake did not return after context cancellation")
	}
}

func TestSSHTransport_HandshakeCancelDuringSessionStart(t *testing.T) {
	t.Parallel()

	addr, execReceived := startStallingSSHServer(t, false)
	assertHandshakeCanceled(t, addr, execReceived)
}

func TestSSHTransport_HandshakeCancelDuringAdvertisement(t *testing.T) {
	t.Parallel()

	addr, execAccepted := startStallingSSHServer(t, true)
	assertHandshakeCanceled(t, addr, execAccepted)
}

func assertHandshakeCanceled(t *testing.T, addr *net.TCPAddr, reached <-chan struct{}) {
	t.Helper()

	tr := NewTransport(sshClientOptions())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errc := make(chan error, 1)
	go func() {
		_, err := tr.Handshake(ctx, &transport.Request{
			URL: &url.URL{
				Scheme: "ssh",
				User:   url.User("git"),
				Host:   addr.String(),
				Path:   "/repo.git",
			},
			Command: transport.UploadPackService,
		})
		errc <- err
	}()

	select {
	case <-reached:
	case <-time.After(5 * time.Second):
		t.Fatal("server did not receive the exec request")
	}
	time.Sleep(20 * time.Millisecond)
	cancel()

	select {
	case err := <-errc:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("Handshake did not return after context cancellation")
	}
}

// startStallingSSHServer starts an SSH server that accepts authentication
// and session channels. When replyExec is false, it leaves the exec request
// unanswered. When true, it accepts the exec request but never writes the
// git advertisement to the session.
func startStallingSSHServer(t *testing.T, replyExec bool) (*net.TCPAddr, <-chan struct{}) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	signer, err := stdssh.ParsePrivateKey(testdata.PEMBytes["ed25519"])
	require.NoError(t, err)

	config := &stdssh.ServerConfig{
		PasswordCallback: func(stdssh.ConnMetadata, []byte) (*stdssh.Permissions, error) {
			return nil, nil
		},
	}
	config.AddHostKey(signer)

	reached := make(chan struct{})
	go func() {
		for {
			tcpConn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				sshConn, chans, reqs, err := stdssh.NewServerConn(tcpConn, config)
				if err != nil {
					_ = tcpConn.Close()
					return
				}
				defer sshConn.Close()
				go stdssh.DiscardRequests(reqs)
				for newChannel := range chans {
					if newChannel.ChannelType() != "session" {
						_ = newChannel.Reject(stdssh.UnknownChannelType, "unknown channel type")
						continue
					}
					ch, chReqs, err := newChannel.Accept()
					if err != nil {
						continue
					}
					go func() {
						defer ch.Close()
						for req := range chReqs {
							if req.Type != "exec" {
								_ = req.Reply(false, nil)
								continue
							}
							if replyExec {
								_ = req.Reply(true, nil)
							}
							select {
							case <-reached:
							default:
								close(reached)
							}
						}
					}()
				}
			}()
		}
	}()

	return ln.Addr().(*net.TCPAddr), reached
}
