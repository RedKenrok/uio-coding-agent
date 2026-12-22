package e2e

import (
	"bytes"
	"encoding/base64"
	byteorder "encoding/binary"
	"fmt"
	"hash/crc32"
	"image"
	"image/png"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// markedPNG returns a small PNG that carries marker in a text chunk, so a test can look for the image's bytes on disk.
func markedPNG(t *testing.T, marker string) []byte {
	t.Helper()
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewGray(image.Rect(0, 0, 30, 20))); err != nil {
		t.Fatal(err)
	}
	data := encoded.Bytes()
	content := append([]byte("tEXt"), "Comment\x00"+marker...)
	chunk := byteorder.BigEndian.AppendUint32(nil, uint32(len(content)-4))
	chunk = append(chunk, content...)
	chunk = byteorder.BigEndian.AppendUint32(chunk, crc32.ChecksumIEEE(content))
	// The text chunk goes before IEND, the last 12 bytes.
	return append(append(bytes.Clone(data[:len(data)-12]), chunk...), data[len(data)-12:]...)
}

// TestImagesReachTheModelOnEachProtocol protects images on every protocol: an attached file goes with the user message, a command that prints an image file returns that image in its result, both reach the provider as base64 while the database stores the bytes once and the request segments only a reference, and purging the conversation removes the image from disk.
func TestImagesReachTheModelOnEachProtocol(t *testing.T) {
	for _, protocol := range []string{"openai-chat", "anthropic", "openai-responses"} {
		t.Run(protocol, func(t *testing.T) {
			fixture := setup(t)
			marker := "IMAGE-MARKER-" + strings.ToUpper(strings.ReplaceAll(protocol, "-", ""))
			data := markedPNG(t, marker)
			if err := os.WriteFile(filepath.Join(fixture.workingDirectory, "shot.png"), data, 0600); err != nil {
				t.Fatal(err)
			}
			server := newProtocolRecorder(t, "cat shot.png")
			server.modelSettings = "image_input = \"supported\"\n"
			server.configure(fixture, protocol)
			fixture.runReal(0, "--trust", "--name", "pictures", "--file", "shot.png", "look")
			requests := server.snapshot()
			encoded := []byte(base64.StdEncoding.EncodeToString(data))
			if len(requests) != 2 || bytes.Count(requests[0], encoded) != 1 || bytes.Count(requests[1], encoded) != 2 {
				t.Fatalf("%d requests: %s", len(requests), requests[len(requests)-1])
			}
			last := string(requests[1])
			wanted := map[string]string{
				"openai-chat":      `"role":"tool","tool_call_id":"wire-call"},{"content":[{"text":"Files printed by the commands of call wire-call:"`,
				"anthropic":        `"type":"tool_result"`,
				"openai-responses": `"type":"function_call_output"`,
			}[protocol]
			if !strings.Contains(last, wanted) || !strings.Contains(last, "[image: PNG 30x20") {
				t.Fatal(last)
			}
			database := fixture.database()
			if images := rowsOf(fixture, `SELECT count(*) FROM media`); images != 1 {
				t.Fatal("images stored:", images)
			}
			var segments string
			if err := database.QueryRow(`SELECT group_concat(replay_json) FROM request_segments`).Scan(&segments); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(segments, string(encoded[:40])) || strings.Count(segments, `"$uio_media"`) != 2 {
				t.Fatal("segments must refer to the image, not hold it:", segments)
			}
			history, _ := fixture.runReal(0, "history", "-c", "pictures")
			events, _ := fixture.runReal(0, "history", "--events", "-c", "pictures")
			size := textutil.Size(int64(len(data)))
			if !strings.Contains(history, "[image shot.png, PNG 30x20, "+size+"]") || !strings.Contains(events, "[image: PNG 30x20, "+size+", shown after the text of this result]") {
				t.Fatal(history)
			}
			if !bytes.Contains(storedBytes(fixture), []byte(marker)) {
				t.Fatal("the image is not on disk before the purge")
			}
			fixture.runReal(0, "delete", "--purge", "pictures", "--json")
			if images := rowsOf(fixture, `SELECT count(*) FROM media`); images != 0 {
				t.Fatal("images left after the purge:", images)
			}
			if bytes.Contains(storedBytes(fixture), []byte(marker)) {
				t.Fatal("the image is still on disk after the purge")
			}
		})
	}
}

// TestImagesNeedAModelThatReadsThem protects the refusal of an attached image before any request, and the note a command's image output becomes, for a model whose record does not say it reads images.
func TestImagesNeedAModelThatReadsThem(t *testing.T) {
	fixture := setup(t)
	picture := markedPNG(t, "x")
	if err := os.WriteFile(filepath.Join(fixture.workingDirectory, "shot.png"), picture, 0600); err != nil {
		t.Fatal(err)
	}
	server := newProtocolRecorder(t, "cat shot.png")
	server.configure(fixture, "openai-responses")
	_, stderr := fixture.runReal(2, "--trust", "--file", "shot.png", "look")
	if !strings.Contains(stderr, "shot.png is an image, and responses/fixture does not read images") || len(server.snapshot()) != 0 {
		t.Fatal(stderr)
	}
	fixture.runReal(0, "--trust", "look")
	requests := server.snapshot()
	if len(requests) != 2 || !strings.Contains(string(requests[1]), "[image: PNG 30x20, "+textutil.Size(int64(len(picture)))+", not shown: this model does not read images]") || strings.Contains(string(requests[1]), "uio-image") {
		t.Fatal(string(requests[len(requests)-1]))
	}
}

// grainyPNG returns a PNG of a gradient with random grain, which compresses about as poorly as a photo, so shrinking it gives a much smaller JPEG.
func grainyPNG(t *testing.T, width, height int) []byte {
	t.Helper()
	picture := image.NewRGBA(image.Rect(0, 0, width, height))
	grain := rand.New(rand.NewPCG(1, 2))
	for index := range picture.Pix {
		picture.Pix[index] = byte(index/4%width*200/width + grain.IntN(4))
		if index%4 == 3 {
			picture.Pix[index] = 255
		}
	}
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, picture); err != nil {
		t.Fatal(err)
	}
	return encoded.Bytes()
}

// TestImagesShrinkToTheSizeTheModelReads protects shrinking on both rule families: an attached image and the same image printed by a command reach the provider at the size the model's rule allows, as one stored JPEG that names the original size.
func TestImagesShrinkToTheSizeTheModelReads(t *testing.T) {
	for _, testCase := range []struct{ protocol, resize, wanted string }{
		{"anthropic", "", "JPEG 2352x1568"},
		{"openai-responses", "image_resize = \"openai-high\"\n", "JPEG 1920x1280"},
	} {
		t.Run(testCase.protocol, func(t *testing.T) {
			fixture := setup(t)
			data := grainyPNG(t, 2400, 1600)
			if err := os.WriteFile(filepath.Join(fixture.workingDirectory, "shot.png"), data, 0600); err != nil {
				t.Fatal(err)
			}
			server := newProtocolRecorder(t, "cat shot.png")
			server.modelSettings = "image_input = \"supported\"\n" + testCase.resize
			server.configure(fixture, testCase.protocol)
			fixture.runReal(0, "--trust", "--file", "shot.png", "look")
			requests := server.snapshot()
			original := []byte(base64.StdEncoding.EncodeToString(data))
			last := string(requests[len(requests)-1])
			if len(requests) != 2 || bytes.Contains(requests[1], original) || strings.Count(last, testCase.wanted+", ") != 2 || !strings.Contains(last, "shrunk from 2400x1600") {
				t.Fatalf("%d requests, original sent %v: %q", len(requests), bytes.Contains(requests[1], original), regexp.MustCompile(`\[image[^\]]*\]`).FindAllString(last, -1))
			}
			if images := rowsOf(fixture, `SELECT count(*) FROM media`); images != 1 {
				t.Fatal("the attached and printed image must be stored once:", images)
			}
		})
	}
}

// onePagePDF is a small uncompressed PDF that carries marker in its catalog, so a test can look for its bytes on disk.
func onePagePDF(marker string) []byte {
	header := "%PDF-1.4\n"
	obj1 := "1 0 obj << /Type /Catalog /Pages 2 0 R /Marker (" + marker + ") >> endobj\n"
	obj2 := "2 0 obj << /Type /Pages /Kids [3 0 R] /Count 1 >> endobj\n"
	obj3 := "3 0 obj << /Type /Page /Parent 2 0 R >> endobj\n"
	o1 := len(header)
	o2 := o1 + len(obj1)
	o3 := o2 + len(obj2)
	xrefOffset := o3 + len(obj3)
	return []byte(fmt.Sprintf("%s%s%s%sxref\n0 4\n0000000000 65535 f \n%010d 00000 n \n%010d 00000 n \n%010d 00000 n \ntrailer << /Size 4 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", header, obj1, obj2, obj3, o1, o2, o3, xrefOffset))
}

// TestDocumentsReachTheModelOnEachProtocol protects PDFs on every protocol: an attached PDF and the same PDF printed by a command reach the provider in the protocol's document part, the database stores it once, history names it, and purging removes it from disk. A model that does not read PDFs is refused before any request.
func TestDocumentsReachTheModelOnEachProtocol(t *testing.T) {
	for _, testCase := range []struct{ protocol, part string }{
		{"openai-chat", `{"file":{"file_data":"data:application/pdf;base64,`},
		{"anthropic", `{"source":{"data":"`},
		{"openai-responses", `{"file_data":"data:application/pdf;base64,`},
	} {
		t.Run(testCase.protocol, func(t *testing.T) {
			fixture := setup(t)
			marker := "PDF-MARKER-" + strings.ToUpper(strings.ReplaceAll(testCase.protocol, "-", ""))
			data := onePagePDF(marker)
			if err := os.WriteFile(filepath.Join(fixture.workingDirectory, "invoice.pdf"), data, 0600); err != nil {
				t.Fatal(err)
			}
			server := newProtocolRecorder(t, "cat invoice.pdf")
			server.modelSettings = "pdf_input = \"supported\"\n"
			server.configure(fixture, testCase.protocol)
			fixture.runReal(0, "--trust", "--name", "papers", "--file", "invoice.pdf", "total?")
			requests := server.snapshot()
			encoded := []byte(base64.StdEncoding.EncodeToString(data))
			if len(requests) != 2 || bytes.Count(requests[0], encoded) != 1 || bytes.Count(requests[1], encoded) != 2 {
				t.Fatalf("%d requests: %s", len(requests), requests[len(requests)-1])
			}
			last := string(requests[1])
			if !strings.Contains(last, testCase.part) || !strings.Contains(last, "[pdf 1: 1 page, "+textutil.Size(int64(len(data)))+", shown after this text]") || !strings.Contains(last, "[pdf: 1 page, "+textutil.Size(int64(len(data)))+", shown after the text of this result]") || !strings.Contains(last, "To see PDF files, print them with cat.") {
				t.Fatal(last)
			}
			if testCase.protocol != "anthropic" && (!strings.Contains(last, `"invoice.pdf"`) || !strings.Contains(last, `"output-1.pdf"`)) {
				t.Fatal("documents need file names:", last)
			}
			if count := rowsOf(fixture, `SELECT count(*) FROM media WHERE media_type='application/pdf' AND pages=1`); count != 1 {
				t.Fatal("documents stored:", count)
			}
			history, _ := fixture.runReal(0, "history", "-c", "papers")
			if !strings.Contains(history, "[pdf invoice.pdf, 1 page, "+textutil.Size(int64(len(data)))+"]") {
				t.Fatal(history)
			}
			fixture.runReal(0, "delete", "--purge", "papers", "--json")
			if bytes.Contains(storedBytes(fixture), []byte(marker)) {
				t.Fatal("the document is still on disk after the purge")
			}
		})
	}
	fixture := setup(t)
	if err := os.WriteFile(filepath.Join(fixture.workingDirectory, "invoice.pdf"), onePagePDF("x"), 0600); err != nil {
		t.Fatal(err)
	}
	server := newProtocolRecorder(t, "cat invoice.pdf")
	server.modelSettings = "image_input = \"supported\"\n"
	server.configure(fixture, "openai-responses")
	_, stderr := fixture.runReal(2, "--trust", "--file", "invoice.pdf", "total?")
	if !strings.Contains(stderr, "invoice.pdf is a PDF, and responses/fixture does not read PDFs") || !strings.Contains(stderr, "pdftotext invoice.pdf -") || len(server.snapshot()) != 0 {
		t.Fatal(stderr)
	}
}
