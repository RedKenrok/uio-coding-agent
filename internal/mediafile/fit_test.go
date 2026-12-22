package mediafile

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"math/rand/v2"
	"testing"
)

// TestRuleSizes protects each resize rule against the worked examples the providers document, and the GPT-6 rule against the token counts measured on gpt-6-luna and gpt-6-sol.
func TestRuleSizes(t *testing.T) {
	for _, testCase := range []struct {
		rule                  string
		width, height         int
		wantWidth, wantHeight int
		tokens                int64
	}{
		{"claude-standard", 1075, 1520, 924, 1307, 1551},
		{"claude-standard", 1920, 1080, 1456, 819, 1560},
		{"claude-standard", 2000, 1500, 1270, 952, 1564},
		{"claude-high", 1920, 1080, 1920, 1080, 2691},
		{"claude-high", 3840, 2160, 2576, 1449, 4784},
		{"claude-high", 2000, 1500, 2000, 1500, 3888},
		{"claude-high", 2880, 2160, 2212, 1659, 4740},
		{"openai-high", 1024, 1024, 1024, 1024, 1229},
		{"openai-high", 2048, 2048, 1600, 1600, 3000},
		{"openai-high", 4096, 512, 2048, 256, 615},
		{"openai-patches", 4096, 512, 4096, 512, 2458},
		{"openai-patches", 3000, 3000, 1600, 1600, 3000},
		{"openai-patches", 5120, 2880, 2104, 1184, 2931},
	} {
		rule := RuleNamed(testCase.rule)
		width, height := rule.Size(testCase.width, testCase.height)
		if width != testCase.wantWidth || height != testCase.wantHeight || rule.Tokens(testCase.width, testCase.height) != testCase.tokens {
			t.Errorf("%s %dx%d: %dx%d, %d tokens", testCase.rule, testCase.width, testCase.height, width, height, rule.Tokens(testCase.width, testCase.height))
		}
	}
	if RuleNamed("") != Rules["claude-high"] {
		t.Fatal("a model without a rule must get the Claude high-resolution rule")
	}
}

// encodedPNG writes a picture as PNG.
func encodedPNG(t *testing.T, picture image.Image) []byte {
	t.Helper()
	var buffer bytes.Buffer
	if err := png.Encode(&buffer, picture); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

// TestFit protects what Fit makes of an image: a photo-like image becomes a smaller JPEG at the size the model reads, a transparent one stays PNG, a flat image whose original is smaller keeps its bytes and names the size the model sees, and with shrinking off nothing but that size and the tokens change.
func TestFit(t *testing.T) {
	// A gradient with random grain compresses poorly as PNG and well as JPEG, like a photo.
	noisy := image.NewRGBA(image.Rect(0, 0, 3000, 2000))
	grain := rand.New(rand.NewPCG(1, 2))
	for index := range noisy.Pix {
		noisy.Pix[index] = byte(index/4%3000/12 + grain.IntN(16))
		if index%4 == 3 {
			noisy.Pix[index] = 255
		}
	}
	original, err := Inspect(encodedPNG(t, noisy))
	if err != nil {
		t.Fatal(err)
	}
	fitted, err := Fit(original, RuleNamed("openai-high"), true)
	if err != nil || fitted.MediaType != "image/jpeg" || fitted.Width != 1920 || fitted.Height != 1280 || fitted.OriginalWidth != 3000 || fitted.Bytes >= original.Bytes || fitted.Tokens != 2880 {
		t.Fatalf("%+v %v", fitted.Describe(), err)
	}
	if again, _ := Fit(original, RuleNamed("openai-high"), true); again.Hash != fitted.Hash {
		t.Fatal("the same original must give the same bytes, so it is stored once")
	}
	unchanged, err := Fit(original, RuleNamed("openai-high"), false)
	if err != nil || unchanged.Hash != original.Hash || unchanged.SeenWidth != 1920 || unchanged.Tokens != 2880 {
		t.Fatalf("%+v %v", unchanged.Describe(), err)
	}
	transparent := image.NewNRGBA(image.Rect(0, 0, 3000, 2000))
	for index := range transparent.Pix {
		transparent.Pix[index] = byte(index/4%3000/12 + grain.IntN(16))
	}
	picture, _ := Inspect(encodedPNG(t, transparent))
	if fitted, err := Fit(picture, RuleNamed("claude-high"), true); err != nil || fitted.MediaType != "image/png" || fitted.OriginalWidth != 3000 {
		t.Fatalf("%+v %v", fitted.Describe(), err)
	}
	flat := image.NewGray(image.Rect(0, 0, 4000, 1000))
	for x := range 4000 {
		flat.SetGray(x, x%1000, color.Gray{Y: 255})
	}
	picture, _ = Inspect(encodedPNG(t, flat))
	if fitted, err := Fit(picture, RuleNamed("claude-high"), true); err != nil || fitted.Hash != picture.Hash || fitted.SeenWidth != 2576 {
		t.Fatalf("%s %v", fitted.Describe(), err)
	}
	small, _ := Inspect(encodedPNG(t, image.NewGray(image.Rect(0, 0, 100, 50))))
	if fitted, _ := Fit(small, RuleNamed("claude-high"), true); fitted.Hash != small.Hash || fitted.SeenWidth != 0 || fitted.Tokens != 8 {
		t.Fatalf("%+v", fitted)
	}
}

// TestFitExtremeAspectRatioClampsToAtLeastOnePixel verifies that 5000x1 and 1x5000 PNGs produce positive dimensions and positive token estimates across all resize rules with shrinking on and off.
func TestFitExtremeAspectRatioClampsToAtLeastOnePixel(t *testing.T) {
	for _, dimensions := range [][2]int{{5000, 1}, {1, 5000}} {
		picture, err := Inspect(encodedPNG(t, image.NewGray(image.Rect(0, 0, dimensions[0], dimensions[1]))))
		if err != nil {
			t.Fatal(dimensions, err)
		}
		for ruleName, rule := range Rules {
			for _, shrink := range []bool{false, true} {
				fitted, err := Fit(picture, rule, shrink)
				if err != nil {
					t.Fatalf("%dx%d rule=%s shrink=%v: %v", dimensions[0], dimensions[1], ruleName, shrink, err)
				}
				if fitted.Width < 1 || fitted.Height < 1 || fitted.Tokens <= 0 {
					t.Fatalf("%dx%d rule=%s shrink=%v: invalid fitted %+v", dimensions[0], dimensions[1], ruleName, shrink, fitted)
				}
				if fitted.SeenWidth != 0 && (fitted.SeenWidth < 1 || fitted.SeenHeight < 1) {
					t.Fatalf("%dx%d rule=%s shrink=%v: invalid seen size %dx%d", dimensions[0], dimensions[1], ruleName, shrink, fitted.SeenWidth, fitted.SeenHeight)
				}
			}
		}
	}
}

// BenchmarkFit measures shrinking a 5K screenshot-sized image, the slowest case a user is likely to meet, which runs once when the image enters a conversation.
func BenchmarkFit(b *testing.B) {
	picture := image.NewRGBA(image.Rect(0, 0, 5120, 2880))
	grain := rand.New(rand.NewPCG(1, 2))
	for index := range picture.Pix {
		picture.Pix[index] = byte(index/4%5120/24 + grain.IntN(8))
	}
	var buffer bytes.Buffer
	if err := png.Encode(&buffer, picture); err != nil {
		b.Fatal(err)
	}
	original, err := Inspect(buffer.Bytes())
	if err != nil {
		b.Fatal(err)
	}
	for b.Loop() {
		if _, err := Fit(original, RuleNamed("claude-high"), true); err != nil {
			b.Fatal(err)
		}
	}
}
