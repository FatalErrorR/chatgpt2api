package chatgptweb

import (
	"bytes"
	"image"
	"os"
	"testing"
)

// A reference image in the VP8X WebP container without alpha (WebP with EXIF or an ICC profile)
// used to fail the whole edit at upload: "cannot identify image file" (old golang.org/x/image).
func TestUploadReadsVP8XWebP(t *testing.T) {
	for _, name := range []string{"vp8x_no_alpha.webp", "vp8x_alpha.webp"} {
		raw, err := os.ReadFile("../upstream/testdata/" + name)
		if err != nil {
			t.Fatal(err)
		}
		config, format, err := image.DecodeConfig(bytes.NewReader(raw))
		if err != nil || format != "webp" || config.Width == 0 || mimeByFormat[format] != "image/webp" {
			t.Fatalf("%s: %v %s %dx%d", name, err, format, config.Width, config.Height)
		}
		if _, _, err := image.Decode(bytes.NewReader(raw)); err != nil {
			t.Fatalf("%s decode: %v", name, err)
		}
	}
}
