package m365

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"time"
)

// emptyReader returns nothing and no error forever, like the reader that
// spun in #190.
type emptyReader struct{}

func (emptyReader) Read([]byte) (int, error) { return 0, nil }
func (emptyReader) Close() error             { return nil }

// blockingReader waits for its context, like a download that gets no data.
type blockingReader struct{ ctx context.Context }

func (b blockingReader) Read([]byte) (int, error) { <-b.ctx.Done(); return 0, b.ctx.Err() }
func (blockingReader) Close() error               { return nil }

func TestGuardedReaderStopsSpinning(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	g := guardDownload(ctx, cancel, emptyReader{})
	defer g.Close()
	_, err := io.ReadFull(g, make([]byte, 10))
	if !errors.Is(err, errNoProgress) {
		t.Fatalf("ReadFull = %v, want errNoProgress", err)
	}
}

func TestGuardedReaderIdle(t *testing.T) {
	old := itemIdle
	itemIdle = 50 * time.Millisecond
	defer func() { itemIdle = old }()
	ctx, cancel := context.WithCancel(context.Background())
	g := guardDownload(ctx, cancel, blockingReader{ctx})
	defer g.Close()
	start := time.Now()
	_, err := g.Read(make([]byte, 10))
	if !errors.Is(err, errNoProgress) || time.Since(start) > 5*time.Second {
		t.Fatalf("Read = %v after %s, want errNoProgress soon", err, time.Since(start))
	}
}

func TestGuardedReaderRunCancelled(t *testing.T) {
	run, stop := context.WithCancel(context.Background())
	ctx, cancel := context.WithCancel(run)
	g := guardDownload(ctx, cancel, emptyReader{})
	defer g.Close()
	stop()
	if _, err := g.Read(make([]byte, 10)); !errors.Is(err, context.Canceled) {
		t.Fatalf("Read after the run was cancelled = %v", err)
	}
}

func TestGuardedReaderPassesData(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	data := bytes.Repeat([]byte("mail "), 100000)
	g := guardDownload(ctx, cancel, io.NopCloser(bytes.NewReader(data)))
	defer g.Close()
	got, err := io.ReadAll(g)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("ReadAll: %d bytes, %v", len(got), err)
	}
}

// Time between reads (the data being stored on a slow storage) does not
// count as an idle download.
func TestGuardedReaderPauseBetweenReads(t *testing.T) {
	old := itemIdle
	itemIdle = 50 * time.Millisecond
	defer func() { itemIdle = old }()
	ctx, cancel := context.WithCancel(context.Background())
	g := guardDownload(ctx, cancel, io.NopCloser(bytes.NewReader([]byte("abcdef"))))
	defer g.Close()
	buf := make([]byte, 2)
	for i := 0; i < 3; i++ {
		if _, err := g.Read(buf); err != nil {
			t.Fatalf("read %d: %v", i, err)
		}
		time.Sleep(150 * time.Millisecond)
	}
	if ctx.Err() != nil {
		t.Fatal("the download was cancelled while no read waited")
	}
}
