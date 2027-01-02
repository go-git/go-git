package transport

import (
	"bufio"
	"context"
	"errors"
	"io"
	"strings"
	"sync"

	internal "github.com/go-git/go-git/v6/internal/transport"
	"github.com/go-git/go-git/v6/plumbing/protocol"
	"github.com/go-git/go-git/v6/plumbing/protocol/capability"
	"github.com/go-git/go-git/v6/plumbing/protocol/packp"
	"github.com/go-git/go-git/v6/storage"
	"github.com/go-git/go-git/v6/utils/ioutil"
)

// StreamSession implements Session over a full-duplex stream.
// Stream transports (SSH, Git TCP, file) call NewStreamSession from
// their Handshake implementation.
type StreamSession struct {
	conn    Conn
	r       *bufio.Reader
	w       io.WriteCloser
	svc     string
	version protocol.Version
	caps    capability.List
	refs    *packp.AdvRefs

	closeOnce sync.Once
	closeErr  error
}

// NewStreamSession creates a session from an open Conn.
// For pack services (upload-pack, receive-pack), it reads the version
// and advertised refs from the stream. For upload-archive, it skips
// that — the archive protocol has no ref advertisement.
func NewStreamSession(conn Conn, service string) (*StreamSession, error) {
	return newStreamSession(conn, service)
}

// NewStreamSessionContext is like NewStreamSession, but closes conn and
// returns ctx.Err() if ctx is done before the handshake completes.
func NewStreamSessionContext(ctx context.Context, conn Conn, service string) (*StreamSession, error) {
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	s, err := newStreamSession(conn, service)
	stopped := stop()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, err
	}
	if !stopped {
		return nil, ctx.Err()
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		_ = conn.Close()
		return nil, ctxErr
	}
	return s, nil
}

func newStreamSession(conn Conn, service string) (*StreamSession, error) {
	r := bufio.NewReader(conn.Reader())
	w := conn.Writer()

	s := &StreamSession{
		conn: conn,
		r:    r,
		w:    w,
		svc:  service,
	}

	if service == UploadArchiveService {
		return s, nil
	}

	ver, err := DiscoverVersion(r)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}

	s.version = ver

	if ver == protocol.V2 {
		// Protocol v2: the server sends a capability advertisement
		// (version line + capability lines) instead of the v0/v1 ref
		// advertisement. References are retrieved lazily via the ls-refs
		// command, so nothing is read here beyond the advertisement.
		adv := &packp.CapabilityAdv{}
		if err := adv.Decode(r); err != nil {
			_ = conn.Close()
			return nil, err
		}
		s.caps = adv.Capabilities
		// Protocol v2 fetch accepts "want <oid>" without the server
		// advertising allow-*-sha1-in-want, so surface the gate as
		// satisfied for exact-SHA1 refspecs (isSupportedRefSpec). The
		// v2 client only sends agent/object-format on the wire, so these
		// never leak into the request (internal.ClientCapabilities).
		s.caps.Set(capability.AllowReachableSHA1InWant)
		s.caps.Set(capability.AllowTipSHA1InWant)
		return s, nil
	}

	ar := &packp.AdvRefs{}
	if err := ar.Decode(r); err != nil && !errors.Is(err, packp.ErrEmptyAdvRefs) {
		_ = conn.Close()
		return nil, err
	}

	// Validate capabilities before returning the session.
	if err := capability.Validate(&ar.Capabilities); err != nil {
		_ = conn.Close()
		return nil, err
	}

	// Source the advertisement's version from the version DiscoverVersion
	// already established, so s.version is the single source of truth rather
	// than relying on AdvRefs.Decode's independent parse of the same line.
	ar.Version = ver
	s.caps = ar.Capabilities
	s.refs = ar

	return s, nil
}

// Capabilities implements PackSession.
func (s *StreamSession) Capabilities() *capability.List { return &s.caps }

// GetRemoteRefs implements Session. For v0/v1 the server advertises every
// reference during the handshake, so opts is ignored. For v2 the references
// are retrieved on demand via the ls-refs command, honoring the ref-prefix
// filters in opts.
func (s *StreamSession) GetRemoteRefs(ctx context.Context, opts *GetRemoteRefsOptions) (*RemoteRefs, error) {
	forPush := s.svc == ReceivePackService
	if s.version == protocol.V2 {
		var prefixes []string
		if opts != nil {
			prefixes = opts.RefPrefixes
		}
		out, err := internal.LsRefs(ctx, s.Command, s.caps, prefixes)
		if err != nil {
			return nil, err
		}
		if !forPush && internal.IsEmptyLsRefs(out) {
			return nil, ErrEmptyRemoteRepository
		}
		rr := NewRemoteRefs(out.References)
		// A ref-prefix can leave HEAD's target out of the result, so take an
		// unborn HEAD from ls-refs rather than inferring it from the refs.
		rr.Unborn = out.UnbornHead
		return rr, nil
	}

	if s.refs == nil {
		return nil, ErrEmptyRemoteRepository
	}
	if !forPush && s.refs.IsEmpty() {
		return nil, ErrEmptyRemoteRepository
	}

	refs, err := s.refs.ResolvedReferences()
	if err != nil {
		return nil, err
	}
	return NewRemoteRefs(refs), nil
}

// Fetch implements PackSession. If ctx is done while Fetch runs, the session
// is closed, even if Fetch then returns nil.
func (s *StreamSession) Fetch(ctx context.Context, st storage.Storer, req *FetchRequest) error {
	stop := s.closeOnDone(ctx)
	defer stop()

	if s.version == protocol.V2 {
		if req.Filter != "" && !internal.FetchSupports(s.caps, "filter") {
			return ErrFilterNotSupported
		}
		if req.Depth > 0 && !internal.FetchSupports(s.caps, "shallow") {
			return ErrShallowNotSupported
		}
		if err := ReconcileObjectFormatV2(st, s.caps); err != nil {
			return err
		}
		// Each negotiation round reuses the persistent stream: Command writes
		// the request and decodes the metadata, leaving s.r at the packfile.
		round := func(args *packp.FetchArgs) (*packp.FetchOutput, io.Reader, error) {
			out := &packp.FetchOutput{}
			if err := s.Command(ctx, "fetch", args, out); err != nil {
				return nil, nil, err
			}
			return out, s.r, nil
		}
		if err := internal.FetchV2(ctx, st, req, round); err != nil {
			return s.wrapStderr(ctx, err)
		}
		return nil
	}

	shallows, err := NegotiatePack(ctx, st, s.caps, false, s.r, s.w, req)
	if err != nil {
		return s.wrapStderr(ctx, err)
	}
	if err := FetchPack(ctx, st, s.caps, io.NopCloser(s.r), shallows, req); err != nil {
		return s.wrapStderr(ctx, err)
	}
	return nil
}

// Push implements PackSession. If ctx is done while Push runs, the session is
// closed, even if Push then returns nil.
func (s *StreamSession) Push(ctx context.Context, st storage.Storer, req *PushRequest) error {
	stop := s.closeOnDone(ctx)
	defer stop()

	if err := SendPack(ctx, st, s.caps, s.w, io.NopCloser(s.r), req); err != nil {
		return s.wrapStderr(ctx, err)
	}
	return nil
}

// Command implements Commander. It builds a Protocol v2 request envelope for
// the named command, encodes it, and decodes the response. The request
// carries the capabilities collected during the handshake (the agent and the
// server's object-format), so callers only provide the command arguments.
//
// Command is only valid on a session that negotiated Protocol v2. If ctx is
// done while Command runs, the session is closed, even if Command then returns
// nil.
func (s *StreamSession) Command(ctx context.Context, cmd string, req packp.CommandArgs, resp packp.Decoder) error {
	if s.version != protocol.V2 {
		return ErrUnsupportedVersion
	}

	stop := s.closeOnDone(ctx)
	defer stop()

	cr := &packp.CommandRequest{
		Command:      cmd,
		Capabilities: s.commandCapabilities(),
		Args:         req,
	}

	if err := cr.Encode(ioutil.NewContextWriter(ctx, s.w)); err != nil {
		return s.wrapStderr(ctx, err)
	}

	if resp != nil {
		if err := resp.Decode(ioutil.NewContextReader(ctx, s.r)); err != nil {
			return s.wrapStderr(ctx, err)
		}
	}

	return nil
}

// commandCapabilities returns the capabilities the client sends with each v2
// command. Both the agent and the object-format are gated on the server having
// advertised them (see internal.ClientCapabilities), so the client never sends
// a capability the server did not offer; the object-format is echoed back so
// both sides agree on the hash algorithm.
func (s *StreamSession) commandCapabilities() capability.List {
	return internal.ClientCapabilities(s.caps)
}

// closeOnDone closes the session once ctx is done, until stop is called. The
// context wrappers cannot end a read or write already in flight, and a write
// to a peer that has stopped reading never ends on its own; closing the
// connection ends both.
func (s *StreamSession) closeOnDone(ctx context.Context) (stop func() bool) {
	return context.AfterFunc(ctx, func() { _ = s.Close() })
}

// wrapStderr checks if the underlying connection has stderr output and
// returns it as a RemoteError so that remote error messages surface at
// the operation site rather than at Close time. The RemoteError wraps err.
func (s *StreamSession) wrapStderr(ctx context.Context, err error) error {
	// Once ctx is done the session is closed, which also ends the remote's
	// stderr, and what it wrote there would replace the error the caller
	// cancelled with. A deadline that is not ctx's own leaves stderr to
	// explain the failure.
	if ctx.Err() != nil {
		return err
	}
	type stderrer interface {
		Stderr() io.Reader
	}
	if se, ok := s.conn.(stderrer); ok {
		if r := se.Stderr(); r != nil {
			b, readErr := io.ReadAll(r)
			if readErr == nil && len(b) > 0 {
				return &RemoteError{Reason: strings.TrimSpace(string(b)), err: err}
			}
		}
	}
	return err
}

// Close implements Session. It is safe to call more than once and
// concurrently: only the first call closes the connection, and later calls
// return its result.
func (s *StreamSession) Close() error {
	s.closeOnce.Do(func() { s.closeErr = s.conn.Close() })
	return s.closeErr
}

// Archive implements Archiver. It speaks the git-upload-archive wire
// protocol over the session's existing connection.
func (s *StreamSession) Archive(ctx context.Context, req *ArchiveRequest) (io.ReadCloser, error) {
	if s.svc != UploadArchiveService {
		return nil, ErrArchiveUnsupported
	}

	rc := ioutil.NewReadCloser(s.conn.Reader(), s.conn)
	archive, err := Archive(ctx, s.conn.Writer(), rc, req)
	if err != nil {
		_ = rc.Close()
		return nil, err
	}

	return archive, nil
}

var (
	_ Session   = (*StreamSession)(nil)
	_ Archiver  = (*StreamSession)(nil)
	_ Commander = (*StreamSession)(nil)
)
