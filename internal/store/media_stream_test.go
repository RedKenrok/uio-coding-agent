package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// TestMediaMetaAndOpenMedia verifies that MediaMeta returns metadata without loading the blob and OpenMedia streams multi-chunk blobs from SQLite byte for byte.
func TestMediaMetaAndOpenMedia(t *testing.T) {
	ctx := context.Background()
	directory, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	database, err := Open(ctx, directory, testOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = database.Close() }()

	// Build a 500 KiB payload spanning multiple 192 KiB chunks.
	payload := make([]byte, 500*1024+17)
	for index := range payload {
		payload[index] = byte((index*31 + 7) % 256)
	}
	sum := sha256.Sum256(payload)
	hash := hex.EncodeToString(sum[:])

	if _, err := database.DB.ExecContext(ctx, `INSERT INTO media(hash,media_type,width,height,pages,data) VALUES (?,?,?,?,?,?)`, hash, core.PDF, 0, 0, 4, payload); err != nil {
		t.Fatal(err)
	}
	meta, err := database.MediaMeta(ctx, hash)
	if err != nil {
		t.Fatal(err)
	}
	if meta.MediaType != core.PDF || meta.Pages != 4 || meta.Bytes != len(payload) || meta.Data != nil {
		t.Fatalf("unexpected MediaMeta: %+v", meta)
	}
	stream, err := database.OpenMedia(ctx, hash)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(stream)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("streamed bytes mismatch: got %d bytes, want %d", len(got), len(payload))
	}
}
