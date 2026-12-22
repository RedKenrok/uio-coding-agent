package mediafile

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/draw"
)

// jpegOrientation returns the EXIF orientation of a JPEG, from 1 to 8, or 1 when it has none. Cameras store a photo as the sensor saw it and record in this tag how to turn it, so a portrait phone photo is stored sideways with orientation 6. Only the segments before the image data are read.
func jpegOrientation(data []byte) int {
	if !bytes.HasPrefix(data, []byte{0xff, 0xd8}) {
		return 1
	}
	for position := 2; position+4 <= len(data) && data[position] == 0xff; {
		marker := data[position+1]
		length := int(binary.BigEndian.Uint16(data[position+2:]))
		// The image data starts at the start of scan marker, and no tag can come after it.
		if marker == 0xda || length < 2 || position+2+length > len(data) {
			return 1
		}
		segment := data[position+4 : position+2+length]
		if marker == 0xe1 && bytes.HasPrefix(segment, []byte("Exif\x00\x00")) {
			return exifOrientation(segment[6:])
		}
		position += 2 + length
	}
	return 1
}

// exifOrientation reads tag 0x0112 from the first image directory of a TIFF structure, the form EXIF data takes. A value outside 1 to 8 counts as 1, because a damaged tag must not turn a photo.
func exifOrientation(tiff []byte) int {
	if len(tiff) < 8 {
		return 1
	}
	var order binary.ByteOrder
	switch string(tiff[:2]) {
	case "II":
		order = binary.LittleEndian
	case "MM":
		order = binary.BigEndian
	default:
		return 1
	}
	directory := int(order.Uint32(tiff[4:]))
	if directory < 8 || directory+2 > len(tiff) {
		return 1
	}
	count := int(order.Uint16(tiff[directory:]))
	for index := 0; index < count; index++ {
		entry := directory + 2 + index*12
		if entry+12 > len(tiff) {
			return 1
		}
		// The orientation is one SHORT, type 3, stored at the start of the value field.
		if order.Uint16(tiff[entry:]) == 0x0112 && order.Uint16(tiff[entry+2:]) == 3 {
			if value := int(order.Uint16(tiff[entry+8:])); value >= 1 && value <= 8 {
				return value
			}
			return 1
		}
	}
	return 1
}

// upright turns an image by its EXIF orientation, so the pixels read the way the camera held them. Orientations 5 to 8 swap the width and the height.
func upright(source image.Image, orientation int) image.Image {
	if orientation <= 1 || orientation > 8 {
		return source
	}
	bounds := source.Bounds()
	width, height := bounds.Dx(), bounds.Dy()
	targetWidth, targetHeight := width, height
	if orientation >= 5 {
		targetWidth, targetHeight = height, width
	}
	// Copying into RGBA first gives one fast pixel layout to read from, whatever the decoder returned.
	pixels := image.NewRGBA(image.Rect(0, 0, width, height))
	draw.Draw(pixels, pixels.Bounds(), source, bounds.Min, draw.Src)
	turned := image.NewRGBA(image.Rect(0, 0, targetWidth, targetHeight))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			targetX, targetY := orientedPoint(x, y, width, height, orientation)
			copy(turned.Pix[turned.PixOffset(targetX, targetY):][:4], pixels.Pix[pixels.PixOffset(x, y):][:4])
		}
	}
	return turned
}

// orientedPoint returns where the stored pixel at x, y of a width by height image belongs once the image is upright. Each case follows the EXIF definition of where the stored first row and first column belong.
func orientedPoint(x, y, width, height, orientation int) (int, int) {
	switch orientation {
	case 2:
		return width - 1 - x, y
	case 3:
		return width - 1 - x, height - 1 - y
	case 4:
		return x, height - 1 - y
	case 5:
		return y, x
	case 6:
		return height - 1 - y, x
	case 7:
		return height - 1 - y, width - 1 - x
	case 8:
		return y, width - 1 - x
	}
	return x, y
}
