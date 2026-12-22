package bash

import (
	"bytes"
	"fmt"
	"image"
	"image/png"
	"strings"
	"testing"
)

// TestBinaryOutput protects what the model receives for output that is not only text: an image written in several pieces as a pipe delivers it, images with text around them, an image for a model that does not read images, and notes for binary output that holds no image or more than images.
func TestBinaryOutput(t *testing.T) {
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewGray(image.Rect(0, 0, 64, 48))); err != nil {
		t.Fatal(err)
	}
	data := encoded.Bytes()
	written := func(parts ...[]byte) *Capture {
		capture := &Capture{Limit: 1 << 20}
		for _, part := range parts {
			// A pipe delivers output in pieces, so an image is written five bytes at a time.
			for start := 0; start < len(part); start += 5 {
				_, _ = capture.Write(part[start:min(start+5, len(part))])
			}
		}
		return capture
	}
	text, summary, pictures := Tool{Images: true}.binaryOutput(written(data))
	if summary != "" || len(pictures) != 1 || pictures[0].Width != 64 || !bytes.Equal(pictures[0].Data, data) || text != "[image: PNG 64x48, 96 bytes, shown after the text of this result]" {
		t.Fatalf("%q %q %v", text, summary, pictures)
	}
	text, summary, pictures = Tool{Images: true}.binaryOutput(written([]byte("a.png\n"), data, []byte("b.png\n"), data, []byte("done\n")))
	if summary != "" || len(pictures) != 2 || text != "a.png\n[image 1: PNG 64x48, 96 bytes, shown after the text of this result]\nb.png\n[image 2: PNG 64x48, 96 bytes, shown after the text of this result]\ndone" {
		t.Fatalf("%q %q %d", text, summary, len(pictures))
	}
	text, _, pictures = Tool{}.binaryOutput(written(data))
	if pictures != nil || text != "[image: PNG 64x48, 96 bytes, not shown: this model does not read images]" {
		t.Fatalf("%q", text)
	}
	if _, summary, _ := (Tool{Images: true}).binaryOutput(written(data, []byte("\x00 trailer"))); !strings.Contains(summary, "holds whole files and other binary data") {
		t.Fatal(summary)
	}
	elf := written([]byte("ELF\x00\x01 data"))
	if _, summary, _ := (Tool{Images: true}).binaryOutput(elf); !strings.HasPrefix(summary, "[binary output, 10 bytes, not shown: only whole PNG, JPEG, GIF and WebP") {
		t.Fatal(summary)
	}
	if _, summary, _ := (Tool{}).binaryOutput(elf); summary != "[binary output, 10 bytes, not shown]" {
		t.Fatal(summary)
	}
	if text, summary, _ := (Tool{Images: true}).binaryOutput(written([]byte("\x89PNG is mentioned in this log line\n"))); summary != "" || !strings.Contains(text, "PNG is mentioned") {
		t.Fatalf("%q %q", text, summary)
	}
}

// TestDocumentOutput protects a PDF in command output: a document without NUL bytes is still found, it keeps the text around it, it is named for the providers and carries its token estimate, and a model that does not read PDFs gets the pdftotext remedy instead.
func TestDocumentOutput(t *testing.T) {
	header := "%PDF-1.4\n"
	obj1 := "1 0 obj << /Type /Catalog /Pages 2 0 R >> endobj\n"
	obj2 := "2 0 obj << /Type /Pages /Kids [3 0 R] /Count 1 >> endobj\n"
	obj3 := "3 0 obj << /Type /Page /Parent 2 0 R >> endobj\n"
	o1 := len(header)
	o2 := o1 + len(obj1)
	o3 := o2 + len(obj2)
	xrefOffset := o3 + len(obj3)
	document := []byte(fmt.Sprintf("%s%s%s%sxref\n0 4\n0000000000 65535 f \n%010d 00000 n \n%010d 00000 n \n%010d 00000 n \ntrailer << /Size 4 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", header, obj1, obj2, obj3, o1, o2, o3, xrefOffset))
	capture := &Capture{Limit: 1 << 20}
	_, _ = capture.Write(append(append([]byte("report.pdf\n"), document...), "done\n"...))
	wantSize := fmt.Sprintf("%d bytes", len(document))
	text, summary, files := Tool{PDFs: true}.binaryOutput(capture)
	if summary != "" || len(files) != 1 || files[0].Name != "output-1.pdf" || files[0].Pages != 1 || files[0].Tokens != 2500 || text != "report.pdf\n[pdf: 1 page, "+wantSize+", shown after the text of this result]\ndone" {
		t.Fatalf("%q %q %+v", text, summary, files)
	}
	text, _, files = Tool{Images: true}.binaryOutput(capture)
	if files != nil || !strings.Contains(text, "[pdf: 1 page, "+wantSize+", not shown: this model does not read PDFs; print the text with: pdftotext FILE -]") {
		t.Fatalf("%q", text)
	}
}

// TestTextFloodKeepsNoRawCopy protects the memory bound for media: text output keeps only its head and tail, while an image after a little text still reaches the model and one after a long text gets a note that says why it is not shown.
func TestTextFloodKeepsNoRawCopy(t *testing.T) {
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewGray(image.Rect(0, 0, 8, 8))); err != nil {
		t.Fatal(err)
	}
	line := []byte(strings.Repeat("x", 1023) + "\n")
	flood := &Capture{Limit: 64 << 10}
	for written := 0; written < 16<<20; written += len(line) {
		_, _ = flood.Write(line)
	}
	if flood.Raw() != nil || len(flood.head)+len(flood.tail) > flood.Limit {
		t.Fatalf("a text flood kept %d raw bytes", len(flood.Raw()))
	}
	_, _ = flood.Write(encoded.Bytes())
	if _, summary, _ := (Tool{Images: true}).binaryOutput(flood); !strings.Contains(summary, "at most 64 KiB of text comes before them") {
		t.Fatal(summary)
	}
	small := &Capture{Limit: 64 << 10}
	_, _ = small.Write(line)
	_, _ = small.Write(encoded.Bytes())
	if _, _, pictures := (Tool{Images: true}).binaryOutput(small); len(pictures) != 1 {
		t.Fatal("an image after a little text must reach the model")
	}
}
