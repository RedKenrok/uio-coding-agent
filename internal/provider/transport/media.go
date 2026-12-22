package transport

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// MaxDocumentBytes bounds the PDFs of one request together. OpenAI refuses more than 50 MB of files in one request, and every later request sends every document of the context again, so the bound leaves room for base64 and for the rest of the request.
const MaxDocumentBytes = 40 << 20

// preparedBody holds a validated HTTP request body that can be opened repeatedly for retries with an exact precomputed Content-Length and bounded streaming memory.
type preparedBody struct {
	length        int64
	unexpandedLen int
	open          func(context.Context) io.ReadCloser
}

// plainPreparedBody wraps a byte slice without media placeholders as a preparedBody.
func plainPreparedBody(body []byte) preparedBody {
	return preparedBody{
		length:        int64(len(body)),
		unexpandedLen: len(body),
		open: func(context.Context) io.ReadCloser {
			return io.NopCloser(bytes.NewReader(body))
		},
	}
}

// mediaPart is one piece of a streamed request body: either a literal byte slice from the rendered body, or a stored media blob to base64-encode on demand.
type mediaPart struct {
	literal []byte
	hash    string
	bytes   int
}

// prepareMediaBody validates every structural media placeholder in body, computes the exact Content-Length after base64 expansion, and returns a preparedBody that streams each blob on demand during HTTP transmission.
func (options Options) prepareMediaBody(ctx context.Context, body []byte) (preparedBody, error) {
	slots, err := core.FindMediaSlots(body)
	if err != nil {
		return preparedBody{}, err
	}
	if len(slots) == 0 {
		return plainPreparedBody(body), nil
	}
	if options.Media == nil && options.MediaMeta == nil && options.MediaStream == nil {
		return preparedBody{}, errors.New("this conversation holds images or PDFs, and the model does not accept them; continue with a model that does, or start a new conversation")
	}
	parts := make([]mediaPart, 0, len(slots)*4+1)
	var totalLength int64
	documentBytes := 0
	cursor := 0
	for _, slot := range slots {
		item, metaErr := options.lookupMediaMeta(ctx, slot.Hash)
		if metaErr != nil {
			return preparedBody{}, fmt.Errorf("stored file %s: %w", slot.Hash[:12], metaErr)
		}
		switch {
		case item.IsDocument() && !options.ReadsDocuments:
			return preparedBody{}, errors.New("this conversation holds PDFs, and the model does not accept them; continue with a model that does, or start a new conversation")
		case !item.IsDocument() && !options.ReadsImages:
			return preparedBody{}, errors.New("this conversation holds images, and the model does not accept them; continue with a model that does, or start a new conversation")
		case item.IsDocument():
			documentBytes += item.Bytes
			if documentBytes > MaxDocumentBytes {
				return preparedBody{}, fmt.Errorf("the PDFs in this conversation's context are larger than %d MiB together, more than a request may carry; run uio compact to summarize them, or start a new conversation", MaxDocumentBytes>>20)
			}
		}
		if slot.Start > cursor {
			prefix := body[cursor:slot.Start]
			parts = append(parts, mediaPart{literal: prefix})
			totalLength += int64(len(prefix))
		}
		opening := `"`
		if slot.Format == core.MediaFormatDataURL {
			opening = `"data:` + item.MediaType + `;base64,`
		}
		openingBytes := []byte(opening)
		parts = append(parts, mediaPart{literal: openingBytes})
		totalLength += int64(len(openingBytes))

		parts = append(parts, mediaPart{hash: slot.Hash, bytes: item.Bytes})
		totalLength += int64(base64.StdEncoding.EncodedLen(item.Bytes))

		closingBytes := []byte{'"'}
		parts = append(parts, mediaPart{literal: closingBytes})
		totalLength += 1
		cursor = slot.End
	}
	if cursor < len(body) {
		suffix := body[cursor:]
		parts = append(parts, mediaPart{literal: suffix})
		totalLength += int64(len(suffix))
	}
	return preparedBody{
		length:        totalLength,
		unexpandedLen: len(body),
		open: func(readCtx context.Context) io.ReadCloser {
			return &mediaStreamReader{
				ctx:     readCtx,
				options: options,
				parts:   parts,
			}
		},
	}, nil
}

// lookupMediaMeta retrieves media metadata without reading the binary payload when MediaMeta is configured, falling back to Media otherwise.
func (options Options) lookupMediaMeta(ctx context.Context, hash string) (core.Media, error) {
	if options.MediaMeta != nil {
		return options.MediaMeta(ctx, hash)
	}
	if options.Media != nil {
		item, err := options.Media(ctx, hash)
		if err != nil {
			return core.Media{}, err
		}
		if item.Bytes == 0 {
			item.Bytes = len(item.Data)
		}
		return item, nil
	}
	return core.Media{}, errors.New("media store unavailable")
}

// openMediaBlob opens a streaming reader for one stored media hash, preferring MediaStream when available so large blobs are never copied whole into memory.
func (options Options) openMediaBlob(ctx context.Context, hash string) (io.ReadCloser, error) {
	if options.MediaStream != nil {
		return options.MediaStream(ctx, hash)
	}
	if options.Media != nil {
		item, err := options.Media(ctx, hash)
		if err != nil {
			return nil, err
		}
		return io.NopCloser(bytes.NewReader(item.Data)), nil
	}
	return nil, errors.New("media store unavailable")
}

// expandMedia materializes the streamed request body into one byte slice. Production HTTP requests stream preparedBody directly without calling this helper.
func (options Options) expandMedia(ctx context.Context, body []byte) ([]byte, error) {
	prepared, err := options.prepareMediaBody(ctx, body)
	if err != nil {
		return nil, err
	}
	reader := prepared.open(ctx)
	defer func() { _ = reader.Close() }()
	expanded, err := io.ReadAll(reader)
	if err != nil {
		return nil, err
	}
	return expanded, nil
}

// mediaStreamReader reads literal request segments and lazily streams and base64-encodes each stored media blob one at a time.
type mediaStreamReader struct {
	ctx     context.Context
	options Options
	parts   []mediaPart
	index   int
	offset  int
	current *base64StreamReader
}

// Read copies the next bytes of the expanded request body into destination without buffering whole media files in memory.
func (stream *mediaStreamReader) Read(destination []byte) (int, error) {
	for {
		if stream.current != nil {
			readBytes, err := stream.current.Read(destination)
			if readBytes > 0 {
				return readBytes, nil
			}
			if errors.Is(err, io.EOF) {
				_ = stream.current.Close()
				stream.current = nil
				stream.index++
				continue
			}
			return 0, err
		}
		if stream.index >= len(stream.parts) {
			return 0, io.EOF
		}
		part := stream.parts[stream.index]
		if part.hash == "" {
			remaining := part.literal[stream.offset:]
			if len(remaining) == 0 {
				stream.index++
				stream.offset = 0
				continue
			}
			copied := copy(destination, remaining)
			stream.offset += copied
			if stream.offset >= len(part.literal) {
				stream.index++
				stream.offset = 0
			}
			return copied, nil
		}
		blobReader, err := stream.options.openMediaBlob(stream.ctx, part.hash)
		if err != nil {
			return 0, fmt.Errorf("stored file %s: %w", part.hash[:12], err)
		}
		stream.current = newBase64StreamReader(blobReader, part.bytes)
	}
}

// Close releases any active media blob stream.
func (stream *mediaStreamReader) Close() error {
	if stream.current != nil {
		err := stream.current.Close()
		stream.current = nil
		return err
	}
	return nil
}

// base64RawChunkBytes is 48 KiB (a multiple of 3 bytes) so each chunk encodes directly into 64 KiB of base64 without carry-over between chunks.
const base64RawChunkBytes = 48 * 1024

// base64StreamReader base64-encodes an underlying io.ReadCloser incrementally using fixed reusable buffers.
type base64StreamReader struct {
	source   io.ReadCloser
	expected int
	read     int
	raw      []byte
	encoded  []byte
	pending  []byte
	done     bool
}

// newBase64StreamReader wraps source with fixed-size encoding buffers and verifies that the exact expected byte count is read so Content-Length never drifts.
func newBase64StreamReader(source io.ReadCloser, expected int) *base64StreamReader {
	return &base64StreamReader{
		source:   source,
		expected: expected,
		raw:      make([]byte, base64RawChunkBytes),
		encoded:  make([]byte, base64.StdEncoding.EncodedLen(base64RawChunkBytes)),
	}
}

// Read returns the next base64-encoded bytes from source.
func (reader *base64StreamReader) Read(destination []byte) (int, error) {
	if len(reader.pending) > 0 {
		copied := copy(destination, reader.pending)
		reader.pending = reader.pending[copied:]
		return copied, nil
	}
	if reader.done {
		return 0, io.EOF
	}
	filled := 0
	for filled < len(reader.raw) {
		readBytes, err := reader.source.Read(reader.raw[filled:])
		filled += readBytes
		if errors.Is(err, io.EOF) {
			reader.done = true
			break
		}
		if err != nil {
			return 0, err
		}
	}
	reader.read += filled
	if reader.done && reader.read != reader.expected {
		return 0, fmt.Errorf("stored media size changed while streaming: read %d bytes, expected %d", reader.read, reader.expected)
	}
	if filled == 0 {
		return 0, io.EOF
	}
	encodedLen := base64.StdEncoding.EncodedLen(filled)
	base64.StdEncoding.Encode(reader.encoded[:encodedLen], reader.raw[:filled])
	reader.pending = reader.encoded[:encodedLen]
	copied := copy(destination, reader.pending)
	reader.pending = reader.pending[copied:]
	return copied, nil
}

// Close closes the underlying blob stream and drops reusable buffer references.
func (reader *base64StreamReader) Close() error {
	reader.raw = nil
	reader.encoded = nil
	reader.pending = nil
	if reader.source != nil {
		err := reader.source.Close()
		reader.source = nil
		return err
	}
	return nil
}
