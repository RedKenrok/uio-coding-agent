package mediafile

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
)

// plainPDF writes a valid PDF with an uncompressed page tree, a proper cross-reference table, and optional trailer/info additions.
func plainPDF(pages int, trailer string) []byte {
	return plainPDFWithTitle(pages, "", trailer)
}

// plainPDFWithTitle writes a valid PDF whose optional /Info dictionary holds a /Title string, to verify that metadata strings cannot spoof headers or page counts.
func plainPDFWithTitle(pages int, title, trailer string) []byte {
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	var offsets []int
	writeObj := func(number int, body string) {
		offsets = append(offsets, buf.Len())
		fmt.Fprintf(&buf, "%d 0 obj %s endobj\n", number, body)
	}
	var kids []string
	for index := range pages {
		kids = append(kids, fmt.Sprintf("%d 0 R", index+3))
	}
	writeObj(1, "<< /Type /Catalog /Pages 2 0 R >>")
	writeObj(2, fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d /Resources << /Font << >> >> >>", strings.Join(kids, " "), pages))
	for index := range pages {
		writeObj(index+3, "<< /Type /Page /Parent 2 0 R >>")
	}
	infoRef := ""
	if title != "" {
		infoNum := pages + 3
		writeObj(infoNum, fmt.Sprintf("<< /Title (%s) >>", title))
		infoRef = fmt.Sprintf("/Info %d 0 R ", infoNum)
	}
	xrefOffset := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n", len(offsets)+1)
	buf.WriteString("0000000000 65535 f \n")
	for _, offset := range offsets {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offset)
	}
	fmt.Fprintf(&buf, "trailer << /Size %d /Root 1 0 R %s%s>>\nstartxref\n%d\n%%%%EOF\n", len(offsets)+1, infoRef, trailer, xrefOffset)
	return buf.Bytes()
}

// streamPDF writes a valid PDF 1.5 file whose page tree sits in a compressed /ObjStm and whose cross-reference table is a compressed /XRef stream.
func streamPDF(t testing.TB) []byte {
	t.Helper()
	return streamPDFWith(t, "")
}

// streamPDFWith is streamPDF with the settings of the /XRef stream. With settings, each row of the table starts with the number of a PNG row filter, here 0 for none.
func streamPDFWith(t testing.TB, settings string) []byte {
	t.Helper()
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.5\n%\xe2\xe3\xcf\xd3\n")
	obj1Offset := buf.Len()
	buf.WriteString("1 0 obj << /Type /Catalog /Pages 2 0 R >> endobj\n")

	obj2 := "<< /Type /Pages /Kids [5 0 R 6 0 R] /Count 7 >>"
	obj5 := "<< /Type /Pages /Count 3 >>"
	obj6 := "<< /Type /Pages /Count 4 >>"
	header := fmt.Sprintf("2 0 5 %d 6 %d ", len(obj2)+1, len(obj2)+1+len(obj5)+1)
	var compressedObjStm bytes.Buffer
	writer := zlib.NewWriter(&compressedObjStm)
	_, _ = writer.Write([]byte(header + obj2 + " " + obj5 + " " + obj6))
	_ = writer.Close()

	obj4Offset := buf.Len()
	fmt.Fprintf(&buf, "4 0 obj << /Type /ObjStm /N 3 /First %d /Filter /FlateDecode /Length %d >>\nstream\r\n", len(header), compressedObjStm.Len())
	buf.Write(compressedObjStm.Bytes())
	buf.WriteString("\nendstream\nendobj\n")

	xrefOffset := buf.Len()
	// Build a /W [1 4 2] cross-reference stream for objects 0..7.
	var xrefRaw bytes.Buffer
	writeRow := func(kind byte, field2 uint32, field3 uint16) {
		if settings != "" {
			xrefRaw.WriteByte(0)
		}
		xrefRaw.WriteByte(kind)
		var b4 [4]byte
		binary.BigEndian.PutUint32(b4[:], field2)
		xrefRaw.Write(b4[:])
		var b2 [2]byte
		binary.BigEndian.PutUint16(b2[:], field3)
		xrefRaw.Write(b2[:])
	}
	writeRow(0, 0, 65535)              // 0: free
	writeRow(1, uint32(obj1Offset), 0) // 1: catalog
	writeRow(2, 4, 0)                  // 2: compressed in ObjStm 4 index 0
	writeRow(0, 0, 0)                  // 3: free
	writeRow(1, uint32(obj4Offset), 0) // 4: ObjStm
	writeRow(2, 4, 1)                  // 5: compressed in ObjStm 4 index 1
	writeRow(2, 4, 2)                  // 6: compressed in ObjStm 4 index 2
	writeRow(1, uint32(xrefOffset), 0) // 7: XRef stream itself

	var compressedXRef bytes.Buffer
	xrefWriter := zlib.NewWriter(&compressedXRef)
	_, _ = xrefWriter.Write(xrefRaw.Bytes())
	_ = xrefWriter.Close()
	fmt.Fprintf(&buf, "7 0 obj << /Type /XRef /Size 8 /W [1 4 2] /Root 1 0 R /Filter /FlateDecode %s /Length %d >>\nstream\n", settings, compressedXRef.Len())
	buf.Write(compressedXRef.Bytes())
	buf.WriteString("\nendstream\nendobj\n")
	fmt.Fprintf(&buf, "startxref\n%d\n%%%%EOF", xrefOffset)
	return buf.Bytes()
}

// incrementalPDF appends an incremental revision to base that updates object 3 with /Rotate 90 and chains /Prev to the original xref table.
func incrementalPDF(base []byte) []byte {
	prevOffset, _ := findStartXRef(base[:bytes.LastIndex(base, pdfEnd)])
	var buf bytes.Buffer
	buf.Write(base)
	obj3Offset := buf.Len()
	buf.WriteString("3 0 obj << /Type /Page /Parent 2 0 R /Rotate 90 >> endobj\n")
	newXRefOffset := buf.Len()
	buf.WriteString("xref\n3 1\n")
	fmt.Fprintf(&buf, "%010d 00000 n \n", obj3Offset)
	fmt.Fprintf(&buf, "trailer << /Size 5 /Root 1 0 R /Prev %d >>\nstartxref\n%d\n%%%%EOF\r\n", prevOffset, newXRefOffset)
	return buf.Bytes()
}

// TestInspectDocument protects reading a PDF's page count and length: an uncompressed tree, a tree in an object stream, an incremental save, titles containing %PDF-1.7 or fake /Type /Pages /Count, encrypted files, missing page counts, and truncated files.
func TestInspectDocument(t *testing.T) {
	saved := incrementalPDF(plainPDF(2, ""))
	titledHeader := plainPDFWithTitle(2, "%PDF-1.7 example", "")
	titledFakeCount := plainPDFWithTitle(3, "/Type /Pages /Count 120", "")
	for name, testCase := range map[string]struct {
		data  []byte
		pages int
	}{
		"plain":             {plainPDF(3, ""), 3},
		"object stream":     {streamPDF(t), 7},
		"row filters":       {streamPDFWith(t, "/DecodeParms <</Predictor 12 /Columns 7>>"), 7},
		"list of settings":  {streamPDFWith(t, "/DecodeParms [<</Predictor 12 /Columns 7>>]"), 7},
		"incremental save":  {saved, 2},
		"title with header": {titledHeader, 2},
		"title with count":  {titledFakeCount, 3},
	} {
		document, err := Inspect(testCase.data)
		if err != nil || document.Pages != testCase.pages || document.MediaType != "application/pdf" || document.Bytes != len(testCase.data) || document.Width != 0 {
			t.Errorf("%s: %+v %v", name, document, err)
		}
	}
	if _, err := Inspect(plainPDF(1, "/Encrypt 9 0 R ")); !errors.Is(err, ErrEncrypted) {
		t.Fatal(err)
	}
	noPagesHead := "%PDF-1.4\n1 0 obj << /Type /Catalog >> endobj\n"
	noPages := fmt.Sprintf("%sxref\n0 2\n0000000000 65535 f \n0000000009 00000 n \ntrailer << /Size 2 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", noPagesHead, len(noPagesHead))
	if _, err := Inspect([]byte(noPages)); err == nil || !strings.Contains(err.Error(), "page tree") {
		t.Fatal(err)
	}
	cut := plainPDF(1, "")
	if _, err := Inspect(cut[:len(cut)-8]); !errors.Is(err, ErrNotWhole) {
		t.Fatal(err)
	}
	if _, err := Inspect(append(plainPDF(1, ""), "trailing words"...)); !errors.Is(err, ErrNotWhole) {
		t.Fatal(err)
	}
}

// TestFindDocuments protects finding PDFs in command output: separated documents, directly concatenated PDFs, and text mentioning %PDF-1.7.
func TestFindDocuments(t *testing.T) {
	first, second := plainPDF(1, ""), streamPDF(t)
	output := bytes.Join([][]byte{[]byte("a.pdf\n"), first, []byte("b.pdf\n"), second, []byte("\nlog: %PDF-1.7 mentioned\n")}, nil)
	found := Find(output)
	if len(found) != 2 || found[0].Offset != 6 || found[0].Media.Pages != 1 || found[1].Media.Pages != 7 || found[1].Offset != 6+len(first)+6 || found[1].Media.Bytes != len(second)+1 {
		t.Fatalf("%+v", found)
	}
	// Two directly concatenated PDFs with no separator must both be extracted accurately.
	concatenated := append(append([]byte{}, plainPDF(2, "")...), plainPDF(4, "")...)
	foundConcat := Find(concatenated)
	if len(foundConcat) != 2 || foundConcat[0].Media.Pages != 2 || foundConcat[1].Media.Pages != 4 {
		t.Fatalf("concatenated PDFs: %+v", foundConcat)
	}
	if found := Find([]byte("grep found %PDF-1.4 in a log\n")); len(found) != 0 {
		t.Fatalf("%+v", found)
	}
}

// TestCheckDocument protects the page and size limits of a PDF and the remedy the refusal names.
func TestCheckDocument(t *testing.T) {
	document, err := Inspect(plainPDF(MaxPages+1, ""))
	if err != nil {
		t.Fatal(err)
	}
	if err := Check(document, "big report.pdf"); err == nil || !strings.Contains(err.Error(), "pdftotext 'big report.pdf' -") {
		t.Fatal(err)
	}
	document, _ = Inspect(plainPDF(MaxPages, ""))
	if err := Check(document, "report.pdf"); err != nil {
		t.Fatal(err)
	}
}

// TestRealDocuments reads PDFs that real writers produced when UIO_TEST_PDFS names a folder of them, with the expected page count in each name, such as report-10.pdf. The suite has no such files, because their writers are not available everywhere.
func TestRealDocuments(t *testing.T) {
	folder := os.Getenv("UIO_TEST_PDFS")
	if folder == "" {
		t.Skip("UIO_TEST_PDFS is not set")
	}
	entries, err := os.ReadDir(folder)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		var pages int
		if _, err := fmt.Sscanf(entry.Name()[strings.LastIndexByte(entry.Name(), '-')+1:], "%d.pdf", &pages); err != nil {
			continue
		}
		data, _ := os.ReadFile(folder + "/" + entry.Name())
		document, err := Inspect(data)
		if err != nil || document.Pages != pages {
			t.Errorf("%s: %d pages, %v", entry.Name(), document.Pages, err)
		}
	}
}
