package e2e

import (
	"bytes"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestContinueConversationWithTextOnlyModelAndSwitchBack verifies that switching a conversation holding an earlier image to a text-only model replaces the image with a short note, tells the user once, and switching back to an image-capable model sends the original image again.
func TestContinueConversationWithTextOnlyModelAndSwitchBack(t *testing.T) {
	fixture := setup(t)
	imageData := markedPNG(t, "SWITCH-MODEL-IMAGE")
	if err := os.WriteFile(filepath.Join(fixture.workingDirectory, "photo.png"), imageData, 0o600); err != nil {
		t.Fatal(err)
	}
	encodedImage := []byte(base64.StdEncoding.EncodeToString(imageData))

	server := newProtocolRecorder(t, "")
	server.modelSettings = "image_input = \"supported\"\n"
	server.configure(fixture, "openai-chat")
	fixture.runReal(0, "settings", "set",
		`models."chat/text-only".context_window`, "200000",
		`models."chat/text-only".max_output_tokens`, "8000",
		`models."chat/text-only".image_input`, "unsupported",
		`models."chat/text-only".pdf_input`, "unsupported",
	)

	// Turn 1: send image on the image-capable model.
	fixture.runReal(0, "--trust", "--tools=off", "--file", "photo.png", "describe this photo")
	requests := server.snapshot()
	if len(requests) != 1 || !bytes.Contains(requests[0], encodedImage) {
		t.Fatalf("expected turn 1 request to carry the base64 image; got %d requests", len(requests))
	}

	// Turn 2: switch to text-only model; earlier image becomes a note and user is told once.
	_, stderrTurn2 := fixture.runReal(0, "--model", "chat/text-only", "--tools=off", "summarize what we discussed")
	if !strings.Contains(stderrTurn2, "does not read") || !strings.Contains(stderrTurn2, "replaced 1 earlier file") {
		t.Fatalf("expected one-time stderr notice on switch to text-only model, got: %q", stderrTurn2)
	}
	requests = server.snapshot()
	if len(requests) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(requests))
	}
	if bytes.Contains(requests[1], encodedImage) {
		t.Fatal("text-only request must not contain the base64 image")
	}
	if !strings.Contains(string(requests[1]), "image omitted: photo.png") || !strings.Contains(string(requests[1]), "does not read images") {
		t.Fatalf("expected omitted-image note in text-only request, got: %s", string(requests[1]))
	}

	// Turn 3: another turn on the same text-only model reuses the epoch and must NOT repeat the notice.
	_, stderrTurn3 := fixture.runReal(0, "--tools=off", "one more text question")
	if strings.Contains(stderrTurn3, "does not read") {
		t.Fatalf("expected one-time notice not to repeat on subsequent text-only turn, got: %q", stderrTurn3)
	}

	// Turn 4: switch back to the image-capable model; original image must be sent again.
	fixture.runReal(0, "--model", "chat/fixture", "--tools=off", "look at the photo again")
	requests = server.snapshot()
	if len(requests) != 4 {
		t.Fatalf("expected 4 requests, got %d", len(requests))
	}
	if !bytes.Contains(requests[3], encodedImage) {
		t.Fatalf("switching back to image-capable model must send the original stored image again; request: %s", string(requests[3]))
	}
}
