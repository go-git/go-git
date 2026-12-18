package sync

import (
	"io"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestGetAndPutBufioReader(t *testing.T) {
	wanted := "someinput"
	r := GetBufioReader(strings.NewReader(wanted))
	if r == nil {
		t.Error("nil was not expected")
	}

	got, err := r.ReadString(0)
	if err != nil && err != io.EOF {
		t.Errorf("unexpected error reading string: %v", err)
	}

	if wanted != got {
		t.Errorf("wanted %q got %q", wanted, got)
	}

	PutBufioReader(r)
}

func TestPutBufioReaderReleasesInput(t *testing.T) {
	t.Parallel()
	released := make(chan struct{})
	input := strings.NewReader("someinput")
	runtime.SetFinalizer(input, func(*strings.Reader) { close(released) })

	r := GetBufioReader(input)
	input = nil
	PutBufioReader(r)

	for i := 0; i < 10; i++ {
		runtime.GC()
		select {
		case <-released:
			runtime.KeepAlive(r)
			return
		case <-time.After(10 * time.Millisecond):
		}
	}
	runtime.KeepAlive(r)
	t.Fatal("pooled bufio.Reader still references its input")
}
