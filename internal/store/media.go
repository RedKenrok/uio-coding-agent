package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// saveMedia stores the bytes of each image or PDF that carries them, once per hash, and records that the conversation refers to it, which keeps the file until the conversation is deleted. A file that is already stored only gains the reference.
func saveMedia(ctx context.Context, connection *sql.Conn, conversation string, media []core.Media) error {
	for _, item := range media {
		if item.Data != nil {
			digest := sha256.Sum256(item.Data)
			if hex.EncodeToString(digest[:]) != item.Hash {
				return errors.New("media hash does not match its bytes")
			}
			if _, err := connection.ExecContext(ctx, `INSERT OR IGNORE INTO media(hash,media_type,width,height,pages,data) VALUES (?,?,?,?,?,?)`, item.Hash, item.MediaType, item.Width, item.Height, item.Pages, item.Data); err != nil {
				return err
			}
		}
		if _, err := connection.ExecContext(ctx, `INSERT OR IGNORE INTO conversation_media(conversation_id,hash) VALUES (?,?)`, conversation, item.Hash); err != nil {
			return err
		}
	}
	return nil
}

// Media reads a stored image or PDF with its bytes, for the request that sends it.
func (store *Store) Media(ctx context.Context, hash string) (core.Media, error) {
	item := core.Media{Hash: hash}
	err := store.DB.QueryRowContext(ctx, `SELECT media_type,width,height,pages,data FROM media WHERE hash=?`, hash).Scan(&item.MediaType, &item.Width, &item.Height, &item.Pages, &item.Data)
	if errors.Is(err, sql.ErrNoRows) {
		return item, errors.New("file is not stored")
	}
	item.Bytes = len(item.Data)
	return item, err
}

// MediaMeta reads a stored image or PDF's metadata and byte length without loading its binary payload into memory.
func (store *Store) MediaMeta(ctx context.Context, hash string) (core.Media, error) {
	item := core.Media{Hash: hash}
	err := store.DB.QueryRowContext(ctx, `SELECT media_type,width,height,pages,length(data) FROM media WHERE hash=?`, hash).Scan(&item.MediaType, &item.Width, &item.Height, &item.Pages, &item.Bytes)
	if errors.Is(err, sql.ErrNoRows) {
		return item, errors.New("file is not stored")
	}
	return item, err
}

// mediaStreamChunkBytes is a multiple of 3 bytes (192 KiB) so streaming reads align cleanly with base64 encoding while keeping peak memory bounded well below large PDF sizes.
const mediaStreamChunkBytes = 192 * 1024

// OpenMedia returns a streaming reader over a stored media blob that reads fixed-size chunks from SQLite on demand instead of loading the entire file into memory at once.
func (store *Store) OpenMedia(ctx context.Context, hash string) (io.ReadCloser, error) {
	var total int
	err := store.DB.QueryRowContext(ctx, `SELECT length(data) FROM media WHERE hash=?`, hash).Scan(&total)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errors.New("file is not stored")
	}
	if err != nil {
		return nil, err
	}
	return &sqliteBlobReader{
		ctx:   ctx,
		db:    store.DB,
		hash:  hash,
		total: total,
	}, nil
}

// sqliteBlobReader streams a SQLite BLOB in bounded chunks via substr(data, offset, count).
type sqliteBlobReader struct {
	ctx    context.Context
	db     *sql.DB
	hash   string
	total  int
	offset int
	buffer []byte
}

// Read fills destination from the current chunk, fetching the next bounded chunk from SQLite when exhausted.
func (reader *sqliteBlobReader) Read(destination []byte) (int, error) {
	if len(reader.buffer) == 0 {
		if reader.offset >= reader.total {
			return 0, io.EOF
		}
		if err := reader.ctx.Err(); err != nil {
			return 0, err
		}
		want := min(mediaStreamChunkBytes, reader.total-reader.offset)
		var chunk []byte
		// SQLite substr uses 1-based byte offsets for BLOB values.
		err := reader.db.QueryRowContext(reader.ctx, `SELECT substr(data, ?, ?) FROM media WHERE hash=?`, reader.offset+1, want, reader.hash).Scan(&chunk)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, errors.New("file is not stored")
		}
		if err != nil {
			return 0, err
		}
		if len(chunk) == 0 {
			return 0, io.ErrUnexpectedEOF
		}
		reader.offset += len(chunk)
		reader.buffer = chunk
	}
	copied := copy(destination, reader.buffer)
	reader.buffer = reader.buffer[copied:]
	if len(reader.buffer) == 0 {
		// Release the chunk backing array once consumed so memory stays bounded.
		reader.buffer = nil
	}
	return copied, nil
}

// Close releases any buffered chunk bytes held by the blob reader.
func (reader *sqliteBlobReader) Close() error {
	reader.buffer = nil
	return nil
}

// messageMedia lists the images and PDFs attached to a user message.
func messageMedia(message Message) []core.Media {
	var media []core.Media
	for _, attachment := range message.Attachments {
		if attachment.Media != nil {
			media = append(media, *attachment.Media)
		}
	}
	return media
}
