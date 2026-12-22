package usecase

import (
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// TestFileSecretsSkipsFIFO verifies that a FIFO named .env never stalls secret collection.
func TestFileSecretsSkipsFIFO(t *testing.T) {
	fifoPath := filepath.Join(t.TempDir(), ".env")
	if err := unix.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if secrets := fileSecrets(fifoPath); len(secrets) != 0 {
			t.Errorf("expected no secrets from FIFO, got %v", secrets)
		}
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("fileSecrets stalled on FIFO .env")
	}
}
