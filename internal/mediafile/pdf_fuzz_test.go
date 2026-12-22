package mediafile

import (
	"bytes"
	"compress/zlib"
	"fmt"
	"strings"
	"testing"
)

// deepPageTreePDF constructs a valid-syntax PDF whose /Pages tree has depth levels and no /Count, exercising page tree recursion bounds.
func deepPageTreePDF(depth int) []byte {
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	var offsets []int
	writeObj := func(number int, body string) {
		offsets = append(offsets, buf.Len())
		fmt.Fprintf(&buf, "%d 0 obj %s endobj\n", number, body)
	}
	writeObj(1, "<< /Type /Catalog /Pages 2 0 R >>")
	for level := 0; level < depth; level++ {
		nodeNum := level + 2
		nextNum := nodeNum + 1
		writeObj(nodeNum, fmt.Sprintf("<< /Type /Pages /Kids [%d 0 R] >>", nextNum))
	}
	writeObj(depth+2, "<< /Type /Page >>")
	xrefOffset := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n0000000000 65535 f \n", len(offsets)+1)
	for _, offset := range offsets {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offset)
	}
	fmt.Fprintf(&buf, "trailer << /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(offsets)+1, xrefOffset)
	return buf.Bytes()
}

// cyclicPageTreePDF constructs a PDF whose /Pages root points back to itself through /Kids.
func cyclicPageTreePDF() []byte {
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	obj1 := buf.Len()
	buf.WriteString("1 0 obj << /Type /Catalog /Pages 2 0 R >> endobj\n")
	obj2 := buf.Len()
	buf.WriteString("2 0 obj << /Type /Pages /Kids [2 0 R] >> endobj\n")
	xref := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 3\n0000000000 65535 f \n%010d 00000 n \n%010d 00000 n \n", obj1, obj2)
	fmt.Fprintf(&buf, "trailer << /Size 3 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", xref)
	return buf.Bytes()
}

// compressionBombPDF constructs a small PDF whose /XRef FlateDecode stream expands past maxInflatedBytes.
func compressionBombPDF() []byte {
	var compressed bytes.Buffer
	writer, _ := zlib.NewWriterLevel(&compressed, zlib.BestCompression)
	zeros := make([]byte, 64*1024)
	for written := 0; written < maxInflatedBytes+256*1024; written += len(zeros) {
		_, _ = writer.Write(zeros)
	}
	_ = writer.Close()

	var buf bytes.Buffer
	buf.WriteString("%PDF-1.5\n")
	xrefOffset := buf.Len()
	fmt.Fprintf(&buf, "1 0 obj << /Type /XRef /Size 2 /W [1 2 1] /Root 2 0 R /Filter /FlateDecode /Length %d >>\nstream\n", compressed.Len())
	buf.Write(compressed.Bytes())
	buf.WriteString("\nendstream\nendobj\n")
	fmt.Fprintf(&buf, "startxref\n%d\n%%%%EOF\n", xrefOffset)
	return buf.Bytes()
}

// hugeLengthStreamPDF constructs a PDF whose stream declares /Length 9223372036854775807 to test integer overflow handling.
func hugeLengthStreamPDF() []byte {
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.5\n")
	xrefOffset := buf.Len()
	buf.WriteString("1 0 obj << /Type /XRef /Size 2 /W [1 2 1] /Root 2 0 R /Length 9223372036854775807 >>\nstream\nabc\nendstream\nendobj\n")
	fmt.Fprintf(&buf, "startxref\n%d\n%%%%EOF\n", xrefOffset)
	return buf.Bytes()
}

// hugeXRefCountPDF constructs a PDF whose xref subsection declares count 9223372036854775807 to test integer overflow handling.
func hugeXRefCountPDF() []byte {
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	xrefOffset := buf.Len()
	buf.WriteString("xref\n0 9223372036854775807\n0000000000 65535 f \ntrailer << /Size 1 /Root 1 0 R >>\n")
	fmt.Fprintf(&buf, "startxref\n%d\n%%%%EOF\n", xrefOffset)
	return buf.Bytes()
}

// cyclicXRefPrevPDF constructs a PDF whose trailer /Prev points back to its own xref offset.
func cyclicXRefPrevPDF() []byte {
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	obj1 := buf.Len()
	buf.WriteString("1 0 obj << /Type /Catalog /Pages 2 0 R >> endobj\n")
	xrefOffset := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 2\n0000000000 65535 f \n%010d 00000 n \n", obj1)
	fmt.Fprintf(&buf, "trailer << /Size 2 /Root 1 0 R /Prev %d >>\nstartxref\n%d\n%%%%EOF\n", xrefOffset, xrefOffset)
	return buf.Bytes()
}

// objStmAmplificationPDF constructs a tiny /ObjStm claiming /N 200000 with only a few bytes of header.
func objStmAmplificationPDF() []byte {
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.5\n")
	obj1 := buf.Len()
	buf.WriteString("1 0 obj << /Type /Catalog /Pages 2 0 R >> endobj\n")
	obj4 := buf.Len()
	buf.WriteString("4 0 obj << /Type /ObjStm /N 200000 /First 4 /Length 12 >>\nstream\n2 0 <<>>    \nendstream\nendobj\n")
	xrefOffset := buf.Len()
	// Uncompressed /XRef stream with /W [1 2 1] pointing object 2 into /ObjStm 4.
	rows := []byte{
		0, 0, 0, 0,
		1, byte(obj1 >> 8), byte(obj1), 0,
		2, 0, 4, 0,
		0, 0, 0, 0,
		1, byte(obj4 >> 8), byte(obj4), 0,
	}
	fmt.Fprintf(&buf, "5 0 obj << /Type /XRef /Size 5 /W [1 2 1] /Root 1 0 R /Length %d >>\nstream\n", len(rows))
	buf.Write(rows)
	buf.WriteString("\nendstream\nendobj\n")
	fmt.Fprintf(&buf, "startxref\n%d\n%%%%EOF\n", xrefOffset)
	return buf.Bytes()
}

// negativeOffsetXRefPDF constructs an /XRef stream with an 8-byte high-bit-set offset pointing to an /ObjStm to test signed-int overflow refusal.
func negativeOffsetXRefPDF() []byte {
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.5\n")
	obj1 := buf.Len()
	buf.WriteString("1 0 obj << /Type /Catalog /Pages 2 0 R >> endobj\n")
	xrefOffset := buf.Len()
	rows := []byte{
		0, 0, 0, 0, 0, 0, 0, 0, 0, 0,
		1, 0, 0, 0, 0, 0, 0, byte(obj1 >> 8), byte(obj1), 0,
		2, 0, 0, 0, 0, 0, 0, 0, 3, 0,
		1, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xfb, 0,
	}
	fmt.Fprintf(&buf, "4 0 obj << /Type /XRef /Size 4 /W [1 8 1] /Root 1 0 R /Length %d >>\nstream\n", len(rows))
	buf.Write(rows)
	buf.WriteString("\nendstream\nendobj\n")
	fmt.Fprintf(&buf, "startxref\n%d\n%%%%EOF\n", xrefOffset)
	return buf.Bytes()
}

// TestHostilePDFsRefusedSafely verifies that pathological PDF structures are refused cleanly without panicking, hanging or allocating unbounded memory.
func TestHostilePDFsRefusedSafely(t *testing.T) {
	cases := map[string][]byte{
		"deep page tree":         deepPageTreePDF(maxPageTreeDepth + 5),
		"cyclic page tree":       cyclicPageTreePDF(),
		"compression bomb":       compressionBombPDF(),
		"huge stream length":     hugeLengthStreamPDF(),
		"huge xref count":        hugeXRefCountPDF(),
		"cyclic xref prev":       cyclicXRefPrevPDF(),
		"objstm map bloat":       objStmAmplificationPDF(),
		"negative 8-byte offset": negativeOffsetXRefPDF(),
		"repeated eof flood":     []byte("%PDF-1.4\n" + strings.Repeat("%%EOF\n", 50_000)),
	}
	for name, payload := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Inspect(payload); err == nil {
				t.Fatalf("%s unexpectedly succeeded", name)
			}
			_ = Find(payload)
		})
	}
	// A page tree within the depth limit must still succeed.
	validDeep := deepPageTreePDF(8)
	document, err := Inspect(validDeep)
	if err != nil || document.Pages != 1 {
		t.Fatalf("expected valid 8-level page tree to yield 1 page, got %+v err=%v", document, err)
	}
}

// seedPDFCorpus adds valid, encrypted, damaged and hostile PDF inputs to f.
func seedPDFCorpus(f *testing.F) {
	f.Add(plainPDF(1, ""))
	f.Add(plainPDF(5, ""))
	f.Add(plainPDF(1, "/Encrypt 9 0 R "))
	f.Add(incrementalPDF(plainPDF(2, "")))
	f.Add(plainPDFWithTitle(2, "%PDF-1.7 /Type /Pages /Count 999", ""))
	f.Add(streamPDF(f))
	f.Add(deepPageTreePDF(4))
	f.Add(deepPageTreePDF(maxPageTreeDepth + 2))
	f.Add(cyclicPageTreePDF())
	f.Add(hugeLengthStreamPDF())
	f.Add(hugeXRefCountPDF())
	f.Add(cyclicXRefPrevPDF())
	f.Add(objStmAmplificationPDF())
	f.Add(negativeOffsetXRefPDF())
	f.Add([]byte("%PDF-1.4\n%%EOF"))
	f.Add([]byte("%PDF-1.5\nstartxref\n0\n%%EOF"))
	f.Add([]byte("not a pdf at all"))
}

// FuzzPDFInspect fuzzes PDF inspection (header, xref chain, object streams, decompression, encryption and page tree) on arbitrary untrusted bytes.
func FuzzPDFInspect(f *testing.F) {
	seedPDFCorpus(f)
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 512*1024 {
			return
		}
		media, err := Inspect(data)
		if err == nil && media.MediaType == "application/pdf" {
			if media.Pages <= 0 || media.Bytes != len(data) {
				t.Fatalf("invalid PDF result: %+v for len %d", media, len(data))
			}
		}
	})
}

// FuzzPDFFind fuzzes PDF extraction from arbitrary mixed command output bytes.
func FuzzPDFFind(f *testing.F) {
	seedPDFCorpus(f)
	f.Add(append(plainPDF(1, ""), plainPDF(2, "")...))
	f.Add([]byte("prefix\n%PDF-1.4\ntrailer\n%%EOF\nsuffix"))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 512*1024 {
			return
		}
		found := Find(data)
		for _, item := range found {
			if item.Offset < 0 || item.Media.Bytes <= 0 || item.Offset+item.Media.Bytes > len(data) {
				t.Fatalf("out of bounds Find result: offset=%d bytes=%d len=%d", item.Offset, item.Media.Bytes, len(data))
			}
		}
	})
}
