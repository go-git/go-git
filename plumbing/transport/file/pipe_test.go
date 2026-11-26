package file

import (
	"bytes"
	"errors"
	"io"
	"slices"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBufferedPipeWriteReturnsBeforeAnyRead(t *testing.T) {
	t.Parallel()

	p := newBufferedPipe()
	answer := bytes.Repeat([]byte("NAK\n"), 1024)

	n, err := p.Write(answer)
	require.NoError(t, err)
	require.Equal(t, len(answer), n)

	got := make([]byte, len(answer))
	_, err = io.ReadFull(p, got)
	require.NoError(t, err)
	assert.Equal(t, answer, got)
}

func TestBufferedPipeWriteWaitsWhileFull(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		p := newBufferedPipe()
		_, err := p.Write(make([]byte, answerBufferSize))
		require.NoError(t, err)

		written := make(chan error, 1)
		go func() {
			_, err := p.Write([]byte("more"))
			written <- err
		}()

		synctest.Wait()
		require.Empty(t, written, "write returned although the buffer was full")

		_, err = p.Read(make([]byte, len("more")))
		require.NoError(t, err)
		require.NoError(t, <-written)
	})
}

func TestBufferedPipeDeliversBytesInOrder(t *testing.T) {
	t.Parallel()

	sent := make([]byte, 5*answerBufferSize+123)
	for i := range sent {
		sent[i] = byte(i * 7)
	}

	p := newBufferedPipe()
	go func() {
		// Chunks that do not divide the buffer size, so that writes end up
		// split at every position of the buffer.
		for chunk := range slices.Chunk(sent, 1000) {
			if _, err := p.Write(chunk); err != nil {
				p.CloseWrite(err)
				return
			}
		}
		p.CloseWrite(nil)
	}()

	var received bytes.Buffer
	buf := make([]byte, 777)
	for {
		n, err := p.Read(buf)
		received.Write(buf[:n])
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
	}
	assert.True(t, bytes.Equal(sent, received.Bytes()), "received bytes differ from the ones sent")
}

func TestBufferedPipeReadWaitsForWrite(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		p := newBufferedPipe()

		read := make(chan string, 1)
		go func() {
			buf := make([]byte, 16)
			n, _ := p.Read(buf)
			read <- string(buf[:n])
		}()

		synctest.Wait()
		require.Empty(t, read, "read returned although nothing was written")

		_, err := p.Write([]byte("NAK\n"))
		require.NoError(t, err)
		assert.Equal(t, "NAK\n", <-read)
	})
}

func TestBufferedPipeCloseWrite(t *testing.T) {
	t.Parallel()

	errServer := errors.New("upload-pack failed")

	tests := []struct {
		name     string
		closeErr error
		want     error
	}{
		{"without an error reads end in EOF", nil, io.EOF},
		{"with an error reads end in that error", errServer, errServer},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			p := newBufferedPipe()
			_, err := p.Write([]byte("buffered"))
			require.NoError(t, err)
			p.CloseWrite(tc.closeErr)
			p.CloseWrite(errors.New("a later close does not count"))

			got := make([]byte, len("buffered"))
			_, err = io.ReadFull(p, got)
			require.NoError(t, err, "what was buffered is read before the close is seen")
			assert.Equal(t, "buffered", string(got))

			for range 2 {
				n, err := p.Read(got)
				assert.Zero(t, n)
				assert.Equal(t, tc.want, err)
			}

			_, err = p.Write([]byte("late"))
			assert.Equal(t, io.ErrClosedPipe, err)
		})
	}
}

func TestBufferedPipeCloseWriteWakesReader(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		p := newBufferedPipe()

		read := make(chan error, 1)
		go func() {
			_, err := p.Read(make([]byte, 1))
			read <- err
		}()

		synctest.Wait()
		p.CloseWrite(nil)
		assert.Equal(t, io.EOF, <-read)
	})
}

func TestBufferedPipeCloseRead(t *testing.T) {
	t.Parallel()

	p := newBufferedPipe()
	_, err := p.Write([]byte("never read"))
	require.NoError(t, err)
	require.NoError(t, p.CloseRead())

	_, err = p.Write([]byte("late"))
	assert.Equal(t, io.ErrClosedPipe, err)

	n, err := p.Read(make([]byte, 16))
	assert.Zero(t, n, "what was buffered is dropped")
	assert.Equal(t, io.ErrClosedPipe, err)
}

func TestBufferedPipeCloseReadFailsWaitingWrite(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		p := newBufferedPipe()

		type result struct {
			n   int
			err error
		}
		written := make(chan result, 1)
		go func() {
			n, err := p.Write(make([]byte, answerBufferSize+1))
			written <- result{n, err}
		}()

		synctest.Wait()
		require.Empty(t, written)

		require.NoError(t, p.CloseRead())
		got := <-written
		assert.Equal(t, answerBufferSize, got.n, "the bytes buffered before the close count as written")
		assert.Equal(t, io.ErrClosedPipe, got.err)
	})
}

// A pack on its way from the server to the client: written in chunks as large
// as the buffer, read 4 KiB at a time, which is what the client's
// bufio.Reader asks for.
func BenchmarkBufferedPipe(b *testing.B) {
	const packSize = 16 << 20

	chunk := make([]byte, answerBufferSize)
	buf := make([]byte, 4096)
	b.SetBytes(packSize)
	b.ReportAllocs()

	for b.Loop() {
		p := newBufferedPipe()
		go func() {
			for range packSize / len(chunk) {
				if _, err := p.Write(chunk); err != nil {
					break
				}
			}
			p.CloseWrite(nil)
		}()

		read := 0
		for {
			n, err := p.Read(buf)
			read += n
			if err != nil {
				break
			}
		}
		if read != packSize {
			b.Fatalf("read %d bytes, want %d", read, packSize)
		}
	}
}
