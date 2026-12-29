// Port of the tests in mj-client/src/image.rs.

package client

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"image/png"
	"strings"
	"testing"
)

func imageNoise(t *testing.T, width, height uint32) []byte {
	t.Helper()
	size, err := checkedRGBALen(width, height)
	if err != nil {
		t.Fatal(err)
	}
	state := uint32(0x1234_5678)
	pixels := make([]byte, size)
	for i := range pixels {
		state = state*1_664_525 + 1_013_904_223
		pixels[i] = byte(state >> 24)
	}
	for i := 3; i < len(pixels); i += 4 {
		pixels[i] = 0xff
	}
	return pixels
}

func TestOversizedInputIsRejectedBeforeDecoding(t *testing.T) {
	_, err := OptimizeImage(make([]byte, MaxImageInputBytes+1))
	if err == nil || !strings.Contains(err.Error(), "64 MiB") {
		t.Fatalf("error = %v", err)
	}
}

func TestNoisyImageIsResizedToFitOutputBudget(t *testing.T) {
	const width, height = 1_600, 1_200
	optimized, err := OptimizeRGBA(width, height, imageNoise(t, width, height))
	if err != nil {
		t.Fatal(err)
	}
	if optimized.MimeType != "image/jpeg" {
		t.Errorf("mime type %q", optimized.MimeType)
	}
	if len(optimized.Bytes) > maxOutputBytes {
		t.Errorf("%d bytes over the budget", len(optimized.Bytes))
	}
	if !(optimized.Width < width || optimized.Height < height) {
		t.Errorf("not resized: %dx%d", optimized.Width, optimized.Height)
	}
}

// A Decision Card shows PNG and JPEG only; OptimizeImage's WebP is refused
// before it decodes anything.
func TestDecisionImageRefusesFormatsViewersMayNotDraw(t *testing.T) {
	webp := append([]byte("RIFF\x00\x00\x00\x00WEBPVP8 "), make([]byte, 32)...)
	if _, err := OptimizeDecisionImage(webp); err == nil || !strings.Contains(err.Error(), "PNG or JPEG") {
		t.Fatalf("WebP: %v", err)
	}
	if _, err := OptimizeDecisionImage(nil); err == nil {
		t.Fatal("empty input accepted")
	}
}

func TestDecisionImageDropsMetadataAndTrailingBytes(t *testing.T) {
	const marker = "GPS: 12.345 N 67.890 W"
	const trailer = "private trailing data"
	// Opaque, so only the PNG input's own format can keep it a PNG.
	pixels := image.NewRGBA(image.Rect(0, 0, 4, 3))
	draw.Draw(pixels, pixels.Bounds(), image.NewUniform(color.RGBA{R: 10, G: 20, B: 30, A: 255}), image.Point{}, draw.Src)
	for _, format := range []string{"jpeg", "png"} {
		t.Run(format, func(t *testing.T) {
			var buf bytes.Buffer
			var input []byte
			switch format {
			case "jpeg":
				if err := jpeg.Encode(&buf, pixels, nil); err != nil {
					t.Fatal(err)
				}
				// APP1 after SOI, with a little-endian TIFF ImageDescription.
				exif := []byte("Exif\x00\x00II*\x00\x08\x00\x00\x00\x01\x00\x0e\x01\x02\x00")
				exif = binary.LittleEndian.AppendUint32(exif, uint32(len(marker)+1))
				exif = binary.LittleEndian.AppendUint32(exif, 26)
				exif = binary.LittleEndian.AppendUint32(exif, 0)
				exif = append(exif, marker+"\x00"...)
				input = binary.BigEndian.AppendUint16([]byte{0xff, 0xd8, 0xff, 0xe1}, uint16(len(exif)+2))
				input = append(input, exif...)
				input = append(input, buf.Bytes()[2:]...)
			case "png":
				if err := png.Encode(&buf, pixels); err != nil {
					t.Fatal(err)
				}
				// Insert a tEXt chunk just before IEND.
				end := buf.Len() - 12
				chunk := []byte("tEXtComment\x00" + marker)
				input = binary.BigEndian.AppendUint32(buf.Bytes()[:end:end], uint32(len(chunk)-4))
				input = append(input, chunk...)
				input = binary.BigEndian.AppendUint32(input, crc32.ChecksumIEEE(chunk))
				input = append(input, buf.Bytes()[end:]...)
			}
			input = append(input, trailer...)
			if original, err := OptimizeImage(input); err != nil || !bytes.Equal(original.Bytes, input) {
				t.Fatalf("ordinary image no longer passes through unchanged: %v", err)
			}
			got, err := OptimizeDecisionImage(input)
			if err != nil {
				t.Fatal(err)
			}
			decoded, _, err := image.Decode(bytes.NewReader(got.Bytes))
			if err != nil {
				t.Fatal(err)
			}
			if got.MimeType != "image/"+format {
				t.Fatalf("decision %s came back as %s", format, got.MimeType)
			}
			if decoded.Bounds() != pixels.Bounds() || got.Width != 4 || got.Height != 3 || len(got.Bytes) > maxOutputBytes {
				t.Fatalf("decoded %v, reported %dx%d, %d bytes", decoded.Bounds(), got.Width, got.Height, len(got.Bytes))
			}
			if bytes.Contains(got.Bytes, []byte(marker)) || bytes.Contains(got.Bytes, []byte(trailer)) {
				t.Fatal("decision image retained metadata or trailing bytes")
			}
		})
	}
}
