package mediafile

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"strings"
	"testing"
)

// encoded returns a small picture in each format the standard library can write.
func encoded(t *testing.T) map[string][]byte {
	t.Helper()
	picture := image.NewPaletted(image.Rect(0, 0, 40, 30), color.Palette{color.Black, color.White})
	picture.Set(3, 4, color.White)
	files := map[string][]byte{}
	var buffer bytes.Buffer
	if err := png.Encode(&buffer, picture); err != nil {
		t.Fatal(err)
	}
	files["image/png"] = bytes.Clone(buffer.Bytes())
	buffer.Reset()
	if err := jpeg.Encode(&buffer, picture, nil); err != nil {
		t.Fatal(err)
	}
	files["image/jpeg"] = bytes.Clone(buffer.Bytes())
	buffer.Reset()
	if err := gif.Encode(&buffer, picture, nil); err != nil {
		t.Fatal(err)
	}
	files["image/gif"] = bytes.Clone(buffer.Bytes())
	files["image/webp"] = webp(40, 30)
	return files
}

// webp builds a lossless WebP container whose header states the size; the pixel data is not needed, because nothing decodes it.
func webp(width, height int) []byte {
	payload := []byte{0x2f, 0, 0, 0, 0, 0, 0, 0, 0, 0}
	binary.LittleEndian.PutUint32(payload[1:], uint32(width-1)|uint32(height-1)<<14)
	chunk := append([]byte("VP8L"), 0, 0, 0, 0)
	binary.LittleEndian.PutUint32(chunk[4:], uint32(len(payload)))
	chunk = append(chunk, payload...)
	file := append([]byte("RIFF"), 0, 0, 0, 0)
	binary.LittleEndian.PutUint32(file[4:], uint32(4+len(chunk)))
	return append(append(file, "WEBP"...), chunk...)
}

// TestInspect protects recognition of each format by its bytes, with the pixel size and a hash of exactly those bytes.
func TestInspect(t *testing.T) {
	for mediaType, data := range encoded(t) {
		picture, err := Inspect(data)
		if err != nil || picture.MediaType != mediaType || picture.Width != 40 || picture.Height != 30 || picture.Bytes != len(data) || len(picture.Hash) != 64 {
			t.Errorf("%s: %+v %v", mediaType, picture, err)
		}
	}
}

// TestInspectRefusesWhatIsNotOneImage protects the rule that only one whole image becomes an image: two images in a row, an image with text before or after it, a cut file and text stay ordinary output.
func TestInspectRefusesWhatIsNotOneImage(t *testing.T) {
	for mediaType, data := range encoded(t) {
		for name, changed := range map[string][]byte{
			"two images": append(bytes.Clone(data), data...),
			"text after": append(bytes.Clone(data), "warning\n"...),
			"cut":        data[:len(data)-3],
			"text first": append([]byte("note\n"), data...),
		} {
			if _, err := Inspect(changed); err == nil {
				t.Errorf("%s with %s was accepted", mediaType, name)
			}
		}
	}
	if _, err := Inspect([]byte("plain text output")); !errors.Is(err, ErrNotWhole) {
		t.Fatal(err)
	}
}

// TestInspectAttachment protects files as phones and other programs write them: a JPEG with a second picture after it gives the first one, and a PDF may end with white space and NUL bytes. Other bytes after a file stay an error.
func TestInspectAttachment(t *testing.T) {
	files := encoded(t)
	picture, document := files["image/jpeg"], plainPDF(2, "")
	for name, testCase := range map[string]struct {
		data  []byte
		bytes int
		extra int
	}{
		"one picture":          {picture, len(picture), 0},
		"two pictures":         {append(bytes.Clone(picture), picture...), len(picture), len(picture)},
		"picture and NUL":      {append(bytes.Clone(picture), 0, 0), len(picture), 0},
		"document and newline": {append(bytes.Clone(document), "\n \r\n\x00"...), len(document), 0},
	} {
		item, extra, err := InspectAttachment(testCase.data)
		if err != nil || item.Bytes != testCase.bytes || len(item.Data) != testCase.bytes || extra != testCase.extra {
			t.Errorf("%s: %d bytes, %d extra, %v", name, item.Bytes, extra, err)
		}
	}
	for name, data := range map[string][]byte{
		"document and text": append(bytes.Clone(document), "text"...),
		"two PNG":           append(bytes.Clone(files["image/png"]), files["image/png"]...),
		"PNG and newline":   append(bytes.Clone(files["image/png"]), '\n'),
		"cut picture":       picture[:len(picture)-2],
	} {
		if _, _, err := InspectAttachment(data); !errors.Is(err, ErrNotWhole) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// TestFind protects finding whole images among text, in any mix of formats, with their offsets, while a signature in text and a cut image stay ordinary bytes.
func TestFind(t *testing.T) {
	files := encoded(t)
	var all []byte
	var offsets []int
	for _, mediaType := range []string{"image/png", "image/jpeg", "image/gif", "image/webp", "image/png"} {
		all = append(all, "GIF89a in a log line, then "+mediaType+":\n"...)
		offsets = append(offsets, len(all))
		all = append(all, files[mediaType]...)
	}
	png := files["image/png"]
	all = append(append(all, "a cut one: "...), png[:len(png)-3]...)
	found := Find(all)
	if len(found) != 5 || found[1].Media.MediaType != "image/jpeg" || found[3].Media.MediaType != "image/webp" || found[0].Media.Hash != found[4].Media.Hash {
		t.Fatal(found)
	}
	for index, item := range found {
		if item.Offset != offsets[index] || item.Media.Width != 40 || item.Media.Height != 30 || cap(item.Media.Data) != item.Media.Bytes {
			t.Errorf("image %d: %d %+v", index, item.Offset, item.Media)
		}
	}
	if found := Find([]byte("plain text, GIF87a and RIFF without an image")); found != nil {
		t.Fatal(found)
	}
}

// TestInspectRefusesAnimatedGIF protects the refusal of animations, which OpenAI does not accept and Anthropic reads only the first frame of.
func TestInspectRefusesAnimatedGIF(t *testing.T) {
	frame := image.NewPaletted(image.Rect(0, 0, 4, 4), color.Palette{color.Black, color.White})
	var buffer bytes.Buffer
	if err := gif.EncodeAll(&buffer, &gif.GIF{Image: []*image.Paletted{frame, frame}, Delay: []int{1, 1}}); err != nil {
		t.Fatal(err)
	}
	if _, err := Inspect(buffer.Bytes()); err == nil || !strings.Contains(err.Error(), "animated GIF") {
		t.Fatal(err)
	}
}

// TestCheck protects the provider limits and the remedy that names the file.
func TestCheck(t *testing.T) {
	picture, err := Inspect(webp(9000, 100))
	if err != nil {
		t.Fatal(err)
	}
	if err := Check(picture, "my shot.webp"); err == nil || !strings.Contains(err.Error(), "magick 'my shot.webp' -resize 2000x2000 png:-") {
		t.Fatal(err)
	}
	if picture, _ = Inspect(webp(8000, 8000)); Check(picture, "a.webp") != nil {
		t.Fatal("an image at the limit was refused")
	}
}
