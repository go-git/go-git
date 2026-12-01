package ioutil

import (
	"context"
	"fmt"
	"io"

	"github.com/go-git/go-git/v6/internal/sync"
)

type ioret struct {
	err error
	n   int
}

type ctxWriter struct {
	w   io.Writer
	ctx context.Context
}

// NewContextWriter wraps a writer to make it respect the given Context.
// When the context is cancelled the returned Writer returns ctx.Err(), but
// only once the underlying write that is already in flight has completed — so
// the underlying writer is guaranteed quiescent after Write returns, letting
// callers close it without racing the in-flight write.
//
// Note that this wrapper DOES NOT ACTUALLY cancel the underlying write, as
// there is no way to do that with the standard Go io interface: the in-flight
// write _will_ happen or hang. Use this sparingly, and make sure the underlying
// write can be unblocked some other way (e.g. closing a connection whose
// context is up) so the cancel path it waits on can return.
//
// Furthermore, in order to protect your memory from being read
// _after_ you've cancelled the context, this io.Writer will
// use a buffer from the memory pool.
func NewContextWriter(ctx context.Context, w io.Writer) io.Writer {
	if ctx == nil {
		ctx = context.Background()
	}
	return &ctxWriter{ctx: ctx, w: w}
}

func (w *ctxWriter) Write(buf []byte) (int, error) {
	ret := make(chan ioret, 1)
	input := make(chan []byte)
	defer close(input)

	// temp will be released when both goroutines stop using it.
	temp := sync.GetByteSlice()

	go func() {
		defer func() {
			if v := recover(); v != nil {
				err := fmt.Errorf("underlying writer resulted in panic: %v", v)
				ret <- ioret{err, 0}
			}

			sync.PutByteSlice(temp)
		}()

		for {
			buf2, ok := <-input
			if !ok {
				return
			}

			n, err := w.w.Write(buf2)
			ret <- ioret{err, n}
		}
	}()

	total := 0

	for len(buf) > 0 {
		n := copy(*temp, buf)
		input <- (*temp)[:n]

		select {
		case <-w.ctx.Done():
			// Wait for the in-flight write to complete.
			<-ret
			return total, w.ctx.Err()
		case write := <-ret:
			if err := w.ctx.Err(); err != nil {
				return total, w.ctx.Err()
			}

			total += write.n
			buf = buf[write.n:]

			if write.err != nil {
				return total, write.err
			}
		}
	}

	return total, nil
}

// ctxReadPeeker is a [ReadPeeker] whose reads and peeks respect a context.
type ctxReadPeeker struct {
	io.Reader
	peeker Peeker
	ctx    context.Context
}

// NewContextReadPeeker wraps a reader that can peek to make both respect the
// given Context, as NewContextReader does for reads: a Peek that blocks
// returns when the context is cancelled, with ctx.Err(). As there, the
// underlying call is not cancelled and may stay blocked, so close the
// connection whose context is up, and do not use the reader afterwards.
func NewContextReadPeeker(ctx context.Context, r ReadPeeker) ReadPeeker {
	return &ctxReadPeeker{Reader: NewContextReader(ctx, r), peeker: r, ctx: ctx}
}

// Peek implements [Peeker].
func (r *ctxReadPeeker) Peek(n int) ([]byte, error) {
	if r.ctx.Done() == nil {
		return r.peeker.Peek(n)
	}

	type result struct {
		data []byte
		err  error
	}
	ret := make(chan result, 1)
	go func() {
		defer func() {
			if v := recover(); v != nil {
				ret <- result{nil, fmt.Errorf("underlying reader resulted in panic: %v", v)}
			}
		}()

		data, err := r.peeker.Peek(n)
		ret <- result{data, err}
	}()

	select {
	case <-r.ctx.Done():
		return nil, r.ctx.Err()
	case res := <-ret:
		if err := r.ctx.Err(); err != nil {
			return nil, err
		}
		return res.data, res.err
	}
}

type ctxReader struct {
	r   io.Reader
	ctx context.Context
}

// NewContextReader wraps a reader to make it respect given Context.
// If there is a blocking read, the returned Reader will return
// whenever the context is cancelled (the return values are n=0
// and err=ctx.Err().)
//
// Note well: this wrapper DOES NOT ACTUALLY cancel the underlying
// read-- there is no way to do that with the standard go io
// interface. So the read and write _will_ happen or hang. So, use
// this sparingly, make sure to cancel the read or write as necessary
// (e.g. closing a connection whose context is up, etc.)
//
// Furthermore, in order to protect your memory from being read
// _before_ you've cancelled the context, this io.Reader will
// use a buffer from the memory pool.
func NewContextReader(ctx context.Context, r io.Reader) io.Reader {
	return &ctxReader{ctx: ctx, r: r}
}

func (r *ctxReader) Read(buf []byte) (int, error) {
	ret := make(chan ioret, 1)

	temp := sync.GetByteSlice()
	window := (*temp)[:min(len(*temp), len(buf))]

	// temp will be released when both goroutines stop using it.
	done := make(chan struct{}, 1)
	defer close(done)

	go func() {
		defer func() {
			if v := recover(); v != nil {
				err := fmt.Errorf("underlying reader resulted in panic: %v", v)
				ret <- ioret{err, 0}
			}

			// wait for the main goroutine to copy from the buffer.
			<-done
			sync.PutByteSlice(temp)
		}()

		n, err := r.r.Read(window)
		ret <- ioret{err, n}
	}()

	select {
	case <-r.ctx.Done():
		return 0, r.ctx.Err()
	case read := <-ret:
		if err := r.ctx.Err(); err != nil {
			return 0, err
		}
		copy(buf, window[:read.n])
		return read.n, read.err
	}
}
