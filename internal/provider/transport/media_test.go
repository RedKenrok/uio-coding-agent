package transport

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// TestExpandMedia protects the expansion of stored media references just before sending: base64 alone in an Anthropic data member, a data URL anywhere else, text that only mentions a reference left alone, a refusal for a model that does not read that kind of file, and the bound on the PDFs of one request.
func TestExpandMedia(t *testing.T) {
	image := core.Media{Hash: strings.Repeat("b", 64), MediaType: "image/png", Width: 2, Height: 3, Data: []byte("pixels")}
	document := core.Media{Hash: strings.Repeat("c", 64), MediaType: core.PDF, Pages: 1, Data: []byte("%PDF-")}
	large := core.Media{Hash: strings.Repeat("d", 64), MediaType: core.PDF, Pages: 1, Data: make([]byte, 21<<20)}
	large.Bytes = len(large.Data)
	lookup := func(_ context.Context, hash string) (core.Media, error) {
		for _, item := range []core.Media{image, document, large} {
			if item.Hash == hash {
				return item, nil
			}
		}
		return core.Media{}, errors.New("unknown")
	}
	reference := image.Reference()
	encoded := base64.StdEncoding.EncodeToString(image.Data)
	body := `{"a":{"data":"` + reference + `"},"b":{"image_url":"` + reference + `"},"c":"mentions \"` + reference + `\"","d":{"file_data":"` + document.Reference() + `"}}`
	both := Options{Media: lookup, ReadsImages: true, ReadsDocuments: true}
	got, err := both.expandMedia(context.Background(), []byte(body))
	want := `{"a":{"data":"` + encoded + `"},"b":{"image_url":"data:image/png;base64,` + encoded + `"},"c":"mentions \"` + reference + `\"","d":{"file_data":"data:application/pdf;base64,JVBERi0="}}`
	if err != nil || string(got) != want {
		t.Fatalf("%s %v", got, err)
	}
	if _, err := (Options{}).expandMedia(context.Background(), []byte(body)); err == nil || !strings.Contains(err.Error(), "does not accept them") {
		t.Fatal(err)
	}
	if _, err := (Options{Media: lookup, ReadsImages: true}).expandMedia(context.Background(), []byte(body)); err == nil || !strings.Contains(err.Error(), "holds PDFs") {
		t.Fatal(err)
	}
	twice := `{"a":{"file_data":"` + large.Reference() + `"},"b":{"file_data":"` + large.Reference() + `"}}`
	if _, err := both.expandMedia(context.Background(), []byte(twice)); err == nil || !strings.Contains(err.Error(), "uio compact") {
		t.Fatal(err)
	}
	plain := []byte(`{"text":"no images"}`)
	if got, err := (Options{}).expandMedia(context.Background(), plain); err != nil || string(got) != string(plain) {
		t.Fatal(string(got), err)
	}
	// Plain text starting with "uio-media:" must never trigger a media lookup or fail expansion.
	literal := []byte(`{"content":"uio-media: an example","output":"uio-media:x:999999999"}`)
	called := false
	guard := Options{Media: func(context.Context, string) (core.Media, error) {
		called = true
		return core.Media{}, errors.New("unexpected media lookup")
	}}
	if got, err := guard.expandMedia(context.Background(), literal); err != nil || string(got) != string(literal) || called {
		t.Fatalf("plain text triggered media expansion: got=%s err=%v called=%v", got, err, called)
	}
}

// patternReader produces size deterministic bytes without allocating a large slice, simulating a streaming SQLite blob read for a 25 MiB PDF.
type patternReader struct {
	remaining int
	position  int
}

// Read writes deterministic bytes into destination until remaining reaches zero.
func (reader *patternReader) Read(destination []byte) (int, error) {
	if reader.remaining == 0 {
		return 0, io.EOF
	}
	count := min(len(destination), reader.remaining)
	for index := 0; index < count; index++ {
		destination[index] = byte((reader.position + index) % 251)
	}
	reader.position += count
	reader.remaining -= count
	return count, nil
}

// Close satisfies io.ReadCloser.
func (reader *patternReader) Close() error { return nil }

// TestStreamMediaExactContentLengthAndBoundedMemory streams a 25 MiB PDF over HTTP and verifies that Content-Length is exact, the streamed bytes match standard base64 encoding byte for byte, and total heap allocation stays near the size of the rest of the request rather than buffering the 25 MiB PDF or its 33 MiB base64 expansion.
func TestStreamMediaExactContentLengthAndBoundedMemory(t *testing.T) {
	const pdfSize = 25 << 20
	document := core.Media{Hash: strings.Repeat("e", 64), MediaType: core.PDF, Pages: 10, Bytes: pdfSize}
	body := []byte(`{"document":{"file_data":"` + document.Reference() + `"}}`)
	expectedEncodedLen := base64.StdEncoding.EncodedLen(pdfSize)
	expectedContentLength := int64(len(`{"document":{"file_data":"data:application/pdf;base64,`) + expectedEncodedLen + len(`"}}`))

	// Compute the SHA-256 of the expected wire payload without retaining it in memory.
	expectedHasher := sha256.New()
	_, _ = expectedHasher.Write([]byte(`{"document":{"file_data":"data:application/pdf;base64,`))
	b64Writer := base64.NewEncoder(base64.StdEncoding, expectedHasher)
	if _, err := io.Copy(b64Writer, &patternReader{remaining: pdfSize}); err != nil {
		t.Fatal(err)
	}
	if err := b64Writer.Close(); err != nil {
		t.Fatal(err)
	}
	_, _ = expectedHasher.Write([]byte(`"}}`))
	expectedDigest := expectedHasher.Sum(nil)

	var receivedLength int64
	var receivedDigest []byte
	var receivedBytes int64
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		receivedLength = request.ContentLength
		hasher := sha256.New()
		n, err := io.Copy(hasher, request.Body)
		if err != nil {
			t.Errorf("server read error: %v", err)
		}
		receivedBytes = n
		receivedDigest = hasher.Sum(nil)
		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	options := Options{
		URL: server.URL,
		MediaMeta: func(context.Context, string) (core.Media, error) {
			return document, nil
		},
		MediaStream: func(context.Context, string) (io.ReadCloser, error) {
			return &patternReader{remaining: pdfSize}, nil
		},
		ReadsDocuments: true,
	}

	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	prepared, err := options.prepareMediaBody(context.Background(), body)
	if err != nil {
		t.Fatal(err)
	}
	if prepared.length != expectedContentLength {
		t.Fatalf("prepared length = %d, want %d", prepared.length, expectedContentLength)
	}
	httpRequest, err := http.NewRequestWithContext(context.Background(), http.MethodPost, server.URL, prepared.open(context.Background()))
	if err != nil {
		t.Fatal(err)
	}
	httpRequest.ContentLength = prepared.length
	response, err := server.Client().Do(httpRequest)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()

	var after runtime.MemStats
	runtime.ReadMemStats(&after)

	if receivedLength != expectedContentLength || receivedBytes != expectedContentLength {
		t.Fatalf("received Content-Length=%d bytes=%d, want %d", receivedLength, receivedBytes, expectedContentLength)
	}
	if string(receivedDigest) != string(expectedDigest) {
		t.Fatal("streamed request bytes differed from expected base64-expanded payload")
	}
	allocatedBytes := after.TotalAlloc - before.TotalAlloc
	// Streaming a 25 MiB PDF (~33.3 MiB base64) must allocate far less than the PDF itself (allow 8 MiB for net/http + test overhead).
	if allocatedBytes > 8<<20 {
		t.Fatalf("streaming a 25 MiB PDF allocated %d bytes (> 8 MiB)", allocatedBytes)
	}
}
