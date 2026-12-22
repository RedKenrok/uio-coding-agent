package mediafile

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"image"
	"image/jpeg"
	"image/png"
	"math"

	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp" // image.Decode reads WebP, which the standard library cannot.

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// Rule is how a provider scales an image before its model reads it, and what the image then costs. Both providers cover the image with square patches and keep the patch count within a budget; the rules differ in the patch size, the edge limit and the tokens per patch.
type Rule struct {
	// Patch is the side of one patch in pixels: 28 for Claude, 32 for OpenAI.
	Patch int
	// MaxEdge is the longest side a model reads. Claude rounds each side up to whole patches before comparing it.
	MaxEdge int
	// Budget is the most patches an image may cover after scaling.
	Budget int
	// TokensPerPatch is the cost of one patch as a fraction, so the count stays exact: Claude charges one token, OpenAI 1.2.
	TokensPerPatch [2]int
}

// Rules are the documented resize rules by the name a model record gives in image_resize. Claude's tiers come from the Anthropic vision guide: Claude 4.7 and later read 2,576 pixels and 4,784 tokens, older models 1,568 and 1,568. OpenAI's come from its images and vision guide for detail "high", which uio asks for: GPT-5.4 to GPT-5.6 read 2,048 pixels and 2,500 patches, and the GPT-6 models measured only the patch budget, with OpenAI's 65,535-pixel limit.
var Rules = map[string]Rule{
	"claude-high":     {Patch: 28, MaxEdge: 2576, Budget: 4784, TokensPerPatch: [2]int{1, 1}},
	"claude-standard": {Patch: 28, MaxEdge: 1568, Budget: 1568, TokensPerPatch: [2]int{1, 1}},
	"openai-high":     {Patch: 32, MaxEdge: 2048, Budget: 2500, TokensPerPatch: [2]int{6, 5}},
	"openai-patches":  {Patch: 32, MaxEdge: 65535, Budget: 2500, TokensPerPatch: [2]int{6, 5}},
}

// RuleNamed returns the rule a model record names. A model without one gets the Claude high-resolution rule, the most generous, so an unknown model loses no detail it could read; its provider scales the image further when it reads less.
func RuleNamed(name string) Rule {
	if rule, ok := Rules[name]; ok {
		return rule
	}
	return Rules["claude-high"]
}

// Size is the size the provider scales an image to. An image that already fits keeps its size, because neither provider enlarges images. Both dimensions are always clamped to at least one pixel.
func (rule Rule) Size(width, height int) (int, int) {
	if width <= 0 || height <= 0 {
		return max(width, 1), max(height, 1)
	}
	if rule.Patch == 28 {
		return rule.claudeSize(width, height)
	}
	return rule.openAISize(width, height)
}

// claudeSize follows the reference implementation in Anthropic's coordinates guide: the largest size with the same aspect ratio whose sides, rounded up to whole patches, stay within the edge limit and whose patches stay within the budget, found by a binary search along the long edge. The short edge rounds half to even, as the live API does.
func (rule Rule) claudeSize(width, height int) (int, int) {
	fits := func(w, h int) bool {
		return ceilDivide(w, rule.Patch)*rule.Patch <= rule.MaxEdge && ceilDivide(h, rule.Patch)*rule.Patch <= rule.MaxEdge && ceilDivide(w, rule.Patch)*ceilDivide(h, rule.Patch) <= rule.Budget
	}
	if fits(width, height) {
		return width, height
	}
	if height > width {
		resizedHeight, resizedWidth := rule.claudeSize(height, width)
		return resizedWidth, resizedHeight
	}
	aspect := float64(width) / float64(height)
	low, high := 1, width
	for low+1 < high {
		middle := (low + high) / 2
		if fits(middle, max(int(math.RoundToEven(float64(middle)/aspect)), 1)) {
			low = middle
		} else {
			high = middle
		}
	}
	return low, max(int(math.RoundToEven(float64(low)/aspect)), 1)
}

// openAISize follows OpenAI's patch-based steps: fit the long side within the edge limit, then, when the patches exceed the budget, scale by the square root of the budget's share and shrink further until both sides fit whole patches, rounding down. Every scaling step clamps width and height to at least one pixel.
func (rule Rule) openAISize(width, height int) (int, int) {
	scaledWidth, scaledHeight := math.Max(float64(width), 1), math.Max(float64(height), 1)
	if long := math.Max(scaledWidth, scaledHeight); long > float64(rule.MaxEdge) {
		scaledWidth = math.Max(math.Round(scaledWidth*float64(rule.MaxEdge)/long), 1)
		scaledHeight = math.Max(math.Round(scaledHeight*float64(rule.MaxEdge)/long), 1)
	}
	patch := float64(rule.Patch)
	if math.Ceil(scaledWidth/patch)*math.Ceil(scaledHeight/patch) <= float64(rule.Budget) {
		return max(int(scaledWidth), 1), max(int(scaledHeight), 1)
	}
	shrink := math.Sqrt(patch * patch * float64(rule.Budget) / (scaledWidth * scaledHeight))
	widthFactor := math.Floor(scaledWidth*shrink/patch) / (scaledWidth * shrink / patch)
	heightFactor := math.Floor(scaledHeight*shrink/patch) / (scaledHeight * shrink / patch)
	if widthFactor > 0 && heightFactor > 0 {
		shrink *= math.Min(widthFactor, heightFactor)
	}
	return max(int(math.Floor(scaledWidth*shrink)), 1), max(int(math.Floor(scaledHeight*shrink)), 1)
}

// Tokens is the input an image of this size costs after the provider has scaled it.
func (rule Rule) Tokens(width, height int) int64 {
	width, height = rule.Size(width, height)
	patches := int64(ceilDivide(width, rule.Patch) * ceilDivide(height, rule.Patch))
	numerator, denominator := int64(rule.TokensPerPatch[0]), int64(rule.TokensPerPatch[1])
	return (patches*numerator + denominator - 1) / denominator
}

// ceilDivide divides and rounds up.
func ceilDivide(value, divisor int) int { return (value + divisor - 1) / divisor }

// Fit prepares an image for a model that reads images by rule. It records the tokens, and either shrinks the image to the size the model reads, when shrink is set, or records that size so the model's text can name it. A shrunk image is written as PNG and, when it has no transparent pixels, as JPEG at quality 90, and the smallest of those and the original is kept: JPEG is far smaller for photos and screenshots, PNG for flat graphics, and Go's PNG encoder can make a shrunk image larger than the original a screenshot tool wrote. The provider scales a kept original to the same size, so the model sees the same pixels either way. A JPEG with an EXIF orientation, such as a portrait phone photo, is turned upright before it is scaled and is always written anew, because the encoders drop the tag that told a viewer to turn it. An image larger than the limits is left as it is, so the caller's check can refuse it. A PDF only gets its token estimate.
func Fit(picture core.Media, rule Rule, shrink bool) (core.Media, error) {
	if picture.IsDocument() {
		picture.Tokens = core.DocumentTokens(picture.Pages)
		return picture, nil
	}
	orientation := 1
	if picture.MediaType == "image/jpeg" {
		orientation = jpegOrientation(picture.Data)
	}
	// The model reads the photo upright, so its size is that of the turned image.
	uprightWidth, uprightHeight := picture.Width, picture.Height
	if orientation >= 5 {
		uprightWidth, uprightHeight = picture.Height, picture.Width
	}
	width, height := rule.Size(uprightWidth, uprightHeight)
	picture.Tokens = rule.Tokens(uprightWidth, uprightHeight)
	resized := width != uprightWidth || height != uprightHeight
	if !resized && orientation == 1 {
		return picture, nil
	}
	if resized {
		picture.SeenWidth, picture.SeenHeight = width, height
	}
	if !shrink || picture.Width > MaxSide || picture.Height > MaxSide {
		return picture, nil
	}
	source, _, err := image.Decode(bytes.NewReader(picture.Data))
	if err != nil {
		return core.Media{}, err
	}
	// The encoders below write no EXIF data, so the pixels themselves have to be turned.
	source = upright(source, orientation)
	scaled := image.NewRGBA(image.Rect(0, 0, width, height))
	// CatmullRom reads every source pixel a target pixel covers, which keeps small text even; the faster filters skip rows when they shrink by more than half. Scaling into an RGBA image takes the library's fast path.
	draw.CatmullRom.Scale(scaled, scaled.Bounds(), source, source.Bounds(), draw.Src, nil)
	best, bestType := []byte(nil), ""
	var encoded bytes.Buffer
	if err = png.Encode(&encoded, scaled); err != nil {
		return core.Media{}, err
	}
	best, bestType = bytes.Clone(encoded.Bytes()), "image/png"
	if scaled.Opaque() {
		encoded.Reset()
		if err = jpeg.Encode(&encoded, scaled, &jpeg.Options{Quality: 90}); err != nil {
			return core.Media{}, err
		}
		if encoded.Len() < len(best) {
			best, bestType = bytes.Clone(encoded.Bytes()), "image/jpeg"
		}
	}
	// A turned photo cannot fall back to its original, which a provider may show sideways.
	if orientation == 1 && picture.Bytes <= len(best) && Check(picture, "FILE") == nil {
		return picture, nil
	}
	digest := sha256.Sum256(best)
	fitted := core.Media{Hash: hex.EncodeToString(digest[:]), MediaType: bestType, Width: width, Height: height, Bytes: len(best), Data: best, Tokens: picture.Tokens}
	if resized {
		fitted.OriginalWidth, fitted.OriginalHeight = uprightWidth, uprightHeight
	}
	return fitted, nil
}
