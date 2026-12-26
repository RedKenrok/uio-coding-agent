// Package mediafile recognizes image and PDF files by their bytes, for the files uio sends to a model: files attached to a prompt and the output of a command that printed one. It also shrinks images to the size a model reads.
package mediafile

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	_ "image/gif"  // DecodeConfig reads GIF headers.
	_ "image/jpeg" // DecodeConfig reads JPEG headers.
	_ "image/png"  // DecodeConfig reads PNG headers.
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// The limits are those of the strictest provider. Anthropic refuses an image above 10 MB of base64, which 5 MiB of bytes stays under, and a side longer than 8,000 pixels. OpenAI accepts more of both.
const (
	MaxBytes = 5 << 20
	MaxSide  = 8000
	// MaxOriginalBytes bounds an image file uio reads to shrink it. A 5120x2880 screenshot is about 10 MiB as PNG, so this leaves room for large screens while decoding stays within a few hundred MiB of memory.
	MaxOriginalBytes = 20 << 20
)

// Sniff names the media type that data starts like, or returns "" when it starts like no image or PDF a model accepts. It needs only the first 12 bytes, so a reader can decide early whether to keep an output's bytes.
func Sniff(data []byte) string {
	switch {
	case bytes.HasPrefix(data, pdfSignature):
		return core.PDF
	case bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")):
		return "image/png"
	case bytes.HasPrefix(data, []byte{0xff, 0xd8, 0xff}):
		return "image/jpeg"
	case bytes.HasPrefix(data, []byte("GIF87a")), bytes.HasPrefix(data, []byte("GIF89a")):
		return "image/gif"
	case len(data) >= 12 && bytes.Equal(data[:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")):
		return "image/webp"
	}
	return ""
}

// ErrNotWhole reports bytes that start like an image or PDF but are not one whole file: a cut or damaged file, or a file with text before or after it.
var ErrNotWhole = errors.New("a cut or damaged image, or other bytes around it")

// Inspect reads the format and the pixel size or page count of data, which must be exactly one whole PNG, JPEG, GIF or WebP image or PDF, and returns it with its hash and bytes. A file attached to a prompt is one file, so two images in one file are refused like any other bytes after the first.
func Inspect(data []byte) (core.Media, error) {
	picture, err := first(data)
	if err == nil && picture.Bytes != len(data) {
		err = ErrNotWhole
	}
	return picture, err
}

// InspectAttachment is Inspect for a file that the user attached, and it allows what programs leave after the end of a file. Phones and cameras store a second picture after a JPEG (the Multi-Picture Format), so the first picture is taken and the number of bytes left out is returned. White space and NUL bytes after a PDF are left out without a count.
func InspectAttachment(data []byte) (core.Media, int, error) {
	item, err := first(data)
	if err != nil {
		return item, 0, err
	}
	extra := len(data) - item.Bytes
	if len(bytes.Trim(data[item.Bytes:], "\x00\t\n\f\r ")) == 0 && (item.IsDocument() || item.MediaType == "image/jpeg") {
		extra = 0
	}
	if extra > 0 && item.MediaType != "image/jpeg" {
		return item, 0, ErrNotWhole
	}
	return item, extra, nil
}

// Found is a whole image or PDF inside a longer output, with the offset it starts at.
type Found struct {
	Offset int
	Media  core.Media
}

// signatures are the first bytes of each format, which Find looks for. A WebP is a RIFF container, so "RIFF" is only a candidate until first checks the WEBP tag behind it.
var signatures = [][]byte{[]byte("\x89PNG\r\n\x1a\n"), {0xff, 0xd8, 0xff}, []byte("GIF87a"), []byte("GIF89a"), []byte("RIFF"), pdfSignature}

// Find returns the whole images and PDFs inside data, in order, such as the images and file names that for f in *.png; do echo $f; cat $f; done prints. Each image format states where an image ends, and a PDF ends with its last end marker before the next PDF, so text before, between and after the files stays out of them. A signature that does not start a whole image, such as GIF89a in a log line or a cut file, is not an image, and its bytes stay part of the output.
func Find(data []byte) []Found {
	var found []Found
	for position := 0; position < len(data); {
		next := -1
		for _, signature := range signatures {
			if index := bytes.Index(data[position:], signature); index >= 0 && (next < 0 || index < next) {
				next = index
			}
		}
		if next < 0 {
			break
		}
		start := position + next
		picture, err := first(data[start:])
		if err != nil {
			position = start + 1
			continue
		}
		found = append(found, Found{Offset: start, Media: picture})
		position = start + picture.Bytes
	}
	return found
}

// first reads the file at the start of data, with its format, pixel size or page count, and hash. An image's structure is walked to its last byte without decoding pixels, which a 8,000 by 8,000 image would need hundreds of megabytes for. The file's Bytes field tells the caller where the next one starts.
func first(data []byte) (core.Media, error) {
	mediaType := Sniff(data)
	var err error
	var length, width, height int
	switch mediaType {
	case core.PDF:
		return firstDocument(data)
	case "image/png":
		length, err = pngLength(data)
	case "image/jpeg":
		length, err = jpegLength(data)
	case "image/gif":
		length, err = gifLength(data)
	case "image/webp":
		width, height, length, err = webpImage(data)
	default:
		return core.Media{}, ErrNotWhole
	}
	if err != nil {
		return core.Media{}, err
	}
	// The capacity is cut too, so an append to one image can never overwrite the next.
	data = data[:length:length]
	if mediaType != "image/webp" {
		config, _, configError := image.DecodeConfig(bytes.NewReader(data))
		if configError != nil {
			return core.Media{}, ErrNotWhole
		}
		width, height = config.Width, config.Height
	}
	if width <= 0 || height <= 0 {
		return core.Media{}, ErrNotWhole
	}
	digest := sha256.Sum256(data)
	return core.Media{Hash: hex.EncodeToString(digest[:]), MediaType: mediaType, Width: width, Height: height, Bytes: length, Data: data}, nil
}

// Check refuses an image or PDF that a provider would refuse, with a remedy that names the command to shrink it. name is the file or command it came from.
func Check(picture core.Media, name string) error {
	if picture.IsDocument() {
		return checkDocument(picture, name)
	}
	if picture.Bytes <= MaxBytes && picture.Width <= MaxSide && picture.Height <= MaxSide {
		return nil
	}
	return fmt.Errorf("%s is %s; the limit is %d MiB and %d pixels per side. Make it smaller with: magick %s -resize 2000x2000 png:- (ImageMagick)", name, picture.Describe(), MaxBytes>>20, MaxSide, shellWord(name))
}

// shellWord quotes a name for the remedy line when it holds anything a shell would split or expand.
func shellWord(name string) string {
	if strings.Trim(name, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789./-_") == "" {
		return name
	}
	return "'" + strings.ReplaceAll(name, "'", `'\''`) + "'"
}

// pngLength walks the chunks of a PNG, checking each CRC, and returns the length up to the end of its IEND chunk.
func pngLength(data []byte) (int, error) {
	position := 8
	for position+12 <= len(data) {
		length := int(binary.BigEndian.Uint32(data[position:]))
		end := position + 12 + length
		if length < 0 || end > len(data) || end < position {
			return 0, ErrNotWhole
		}
		kind := data[position+4 : position+8]
		if crc32.ChecksumIEEE(data[position+4:position+8+length]) != binary.BigEndian.Uint32(data[position+8+length:]) {
			return 0, ErrNotWhole
		}
		if string(kind) == "IEND" {
			return end, nil
		}
		position = end
	}
	return 0, ErrNotWhole
}

// jpegLength walks the markers of a JPEG, through the entropy-coded data after each start of scan, and returns the length up to its end-of-image marker.
func jpegLength(data []byte) (int, error) {
	position := 2
	for position+2 <= len(data) {
		if data[position] != 0xff {
			return 0, ErrNotWhole
		}
		marker := data[position+1]
		switch {
		case marker == 0xff:
			// A marker may be preceded by fill bytes.
			position++
			continue
		case marker == 0xd9:
			return position + 2, nil
		case marker == 0xd8:
			return 0, ErrNotWhole
		case marker == 0x01 || marker >= 0xd0 && marker <= 0xd7:
			position += 2
			continue
		}
		if position+4 > len(data) {
			return 0, ErrNotWhole
		}
		position += 2 + int(binary.BigEndian.Uint16(data[position+2:]))
		if marker != 0xda {
			continue
		}
		// Entropy-coded data runs to the next marker: a 0xff that is not followed by a stuffed 0x00 or a restart marker.
		for position+1 < len(data) && (data[position] != 0xff || data[position+1] == 0x00 || data[position+1] >= 0xd0 && data[position+1] <= 0xd7) {
			position++
		}
	}
	return 0, ErrNotWhole
}

// gifLength walks the blocks of a GIF and returns the length up to its trailer. An animation is refused, because OpenAI documents only still GIFs and Anthropic reads only the first frame.
func gifLength(data []byte) (int, error) {
	if len(data) < 13 {
		return 0, ErrNotWhole
	}
	position := 13
	if flags := data[10]; flags&0x80 != 0 {
		position += 3 << (flags&0x07 + 1)
	}
	frames := 0
	subBlocks := func() bool {
		for position < len(data) {
			size := int(data[position])
			position += 1 + size
			if size == 0 {
				return true
			}
		}
		return false
	}
	for position < len(data) {
		switch data[position] {
		case 0x3b:
			if frames == 0 {
				return 0, ErrNotWhole
			}
			return position + 1, nil
		case 0x21:
			position += 2
			if !subBlocks() {
				return 0, ErrNotWhole
			}
		case 0x2c:
			frames++
			if frames > 1 {
				return 0, errors.New("an animated GIF; send one frame, for example with: magick 'FILE[0]' png:-")
			}
			if position+10 > len(data) {
				return 0, ErrNotWhole
			}
			flags := data[position+9]
			position += 10
			if flags&0x80 != 0 {
				position += 3 << (flags&0x07 + 1)
			}
			// The LZW minimum code size comes before the image data's sub-blocks.
			position++
			if !subBlocks() {
				return 0, ErrNotWhole
			}
		default:
			return 0, ErrNotWhole
		}
	}
	return 0, ErrNotWhole
}

// webpImage reads the canvas size of a WebP from its first chunk and the length of its RIFF container. Go's standard library cannot decode WebP, and its chunk headers state the size.
func webpImage(data []byte) (width, height, length int, err error) {
	if len(data) < 30 {
		return 0, 0, 0, ErrNotWhole
	}
	size := int(binary.LittleEndian.Uint32(data[4:]))
	// A RIFF chunk of odd size is padded with one byte, which some writers leave out at the very end of a file.
	length = size + 8 + size&1
	if length > len(data) && size+8 == len(data) {
		length = size + 8
	}
	if size < 22 || length > len(data) {
		return 0, 0, 0, ErrNotWhole
	}
	chunk := data[12:length]
	switch string(chunk[:4]) {
	case "VP8 ":
		frame := chunk[8:]
		if len(frame) < 10 || !bytes.Equal(frame[3:6], []byte{0x9d, 0x01, 0x2a}) {
			return 0, 0, 0, ErrNotWhole
		}
		return int(binary.LittleEndian.Uint16(frame[6:]) & 0x3fff), int(binary.LittleEndian.Uint16(frame[8:]) & 0x3fff), length, nil
	case "VP8L":
		frame := chunk[8:]
		if len(frame) < 5 || frame[0] != 0x2f {
			return 0, 0, 0, ErrNotWhole
		}
		bits := binary.LittleEndian.Uint32(frame[1:])
		return int(bits&0x3fff) + 1, int(bits>>14&0x3fff) + 1, length, nil
	case "VP8X":
		header := chunk[8:]
		if len(header) < 10 {
			return 0, 0, 0, ErrNotWhole
		}
		if header[0]&0x02 != 0 {
			return 0, 0, 0, errors.New("an animated WebP; send one frame, for example with: magick 'FILE[0]' png:-")
		}
		return int(uint32(header[4])|uint32(header[5])<<8|uint32(header[6])<<16) + 1, int(uint32(header[7])|uint32(header[8])<<8|uint32(header[9])<<16) + 1, length, nil
	}
	return 0, 0, 0, ErrNotWhole
}
