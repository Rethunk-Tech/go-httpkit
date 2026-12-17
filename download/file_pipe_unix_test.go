//go:build unix

package download

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestFileDoesNotHangOnANamedPipeSidecar(t *testing.T) {
	t.Parallel()
	dest := filepath.Join(t.TempDir(), "f")
	if err := syscall.Mkfifo(Sidecar(dest), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := bodyServer(t, resumeBody, nil)
	done := make(chan error, 1)
	go func() { done <- fetch(t, srv, dest, Options{}) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("File hung opening a named-pipe sidecar")
	}
}

func TestFileDoesNotHangOnANamedPipeDest(t *testing.T) {
	t.Parallel()
	dest := filepath.Join(t.TempDir(), "f")
	if err := syscall.Mkfifo(dest, 0o600); err != nil {
		t.Fatal(err)
	}
	srv := bodyServer(t, resumeBody, nil)
	done := make(chan error, 1)
	go func() { done <- fetch(t, srv, dest, Options{}) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("File wrote through a named-pipe dest")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("File hung opening a named-pipe dest")
	}
}

func TestFileDoesNotWriteIntoANamedPipe(t *testing.T) {
	t.Parallel()
	dest := filepath.Join(t.TempDir(), "f")
	if err := syscall.Mkfifo(dest, 0o600); err != nil {
		t.Fatal(err)
	}
	// Held open read-write and non-blocking before fetch: anything written lands in the pipe buffer, and the
	// check reads it without waiting for a writer to come or go.
	pipe, err := os.OpenFile(dest, os.O_RDWR|syscall.O_NONBLOCK, 0) //nolint:gosec // G304: dest is the FIFO this test created.
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pipe.Close() }()
	srv := bodyServer(t, resumeBody, nil)
	_ = fetch(t, srv, dest, Options{})
	buf := make([]byte, 64<<10)
	n, err := syscall.Read(int(pipe.Fd()), buf)
	if err != nil && !errors.Is(err, syscall.EAGAIN) {
		t.Fatal(err)
	}
	if n > 0 {
		t.Fatalf("the download was written into the named pipe: %q", buf[:n])
	}
}
