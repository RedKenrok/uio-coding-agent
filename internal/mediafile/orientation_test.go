package mediafile

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"testing"
)

// withOrientation returns a JPEG of picture with an EXIF segment that holds the orientation, written big endian as many cameras do.
func withOrientation(t *testing.T, picture image.Image, orientation byte) []byte {
	t.Helper()
	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, picture, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	tiff := []byte{'M', 'M', 0, 42, 0, 0, 0, 8, 0, 1, 0x01, 0x12, 0, 3, 0, 0, 0, 1, 0, orientation, 0, 0, 0, 0, 0, 0}
	payload := append([]byte("Exif\x00\x00"), tiff...)
	segment := append([]byte{0xff, 0xe1, byte((len(payload) + 2) >> 8), byte(len(payload) + 2)}, payload...)
	data := encoded.Bytes()
	return append(append(append([]byte{}, data[:2]...), segment...), data[2:]...)
}

// TestFitTurnsPhotosUpright protects every EXIF orientation: a stored image with a red block at its first corner and a green block at the end of its first row comes out with the blocks where the EXIF definition puts them, and with the width and height swapped for orientations 5 to 8.
func TestFitTurnsPhotosUpright(t *testing.T) {
	stored := image.NewRGBA(image.Rect(0, 0, 64, 32))
	for y := 0; y < 32; y++ {
		for x := 0; x < 64; x++ {
			stored.Set(x, y, color.White)
			if y < 16 && x < 16 {
				stored.Set(x, y, color.RGBA{R: 255, A: 255})
			}
			if y < 16 && x >= 48 {
				stored.Set(x, y, color.RGBA{G: 255, A: 255})
			}
		}
	}
	// The corners name where the stored first corner (red) and the end of the first row (green) belong in the upright image.
	for _, testCase := range []struct {
		orientation byte
		red, green  string
	}{
		{1, "top left", "top right"},
		{2, "top right", "top left"},
		{3, "bottom right", "bottom left"},
		{4, "bottom left", "bottom right"},
		{5, "top left", "bottom left"},
		{6, "top right", "bottom right"},
		{7, "bottom right", "top right"},
		{8, "bottom left", "top left"},
	} {
		picture, err := Inspect(withOrientation(t, stored, testCase.orientation))
		if err != nil {
			t.Fatal(err)
		}
		fitted, err := Fit(picture, RuleNamed("claude-high"), true)
		if err != nil {
			t.Fatal(err)
		}
		result, _, err := image.Decode(bytes.NewReader(fitted.Data))
		if err != nil {
			t.Fatal(err)
		}
		width, height := result.Bounds().Dx(), result.Bounds().Dy()
		wantWidth, wantHeight := 64, 32
		if testCase.orientation >= 5 {
			wantWidth, wantHeight = 32, 64
		}
		if width != wantWidth || height != wantHeight || fitted.Width != wantWidth || fitted.OriginalWidth != 0 {
			t.Fatalf("orientation %d: %dx%d, recorded %dx%d", testCase.orientation, width, height, fitted.Width, fitted.Height)
		}
		corner := map[string]image.Point{"top left": {8, 8}, "top right": {width - 8, 8}, "bottom left": {8, height - 8}, "bottom right": {width - 8, height - 8}}
		if red, green, _, _ := result.At(corner[testCase.red].X, corner[testCase.red].Y).RGBA(); red < 0xc000 || green > 0x4000 {
			t.Errorf("orientation %d: no red block at the %s", testCase.orientation, testCase.red)
		}
		if red, green, _, _ := result.At(corner[testCase.green].X, corner[testCase.green].Y).RGBA(); green < 0xc000 || red > 0x4000 {
			t.Errorf("orientation %d: no green block at the %s", testCase.orientation, testCase.green)
		}
	}
}
