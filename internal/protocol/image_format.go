package protocol

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	DefaultImageFormatPolicy = "auto"
	defaultMaxImageBytes     = 32 * 1024 * 1024
	defaultMaxImagePixels    = 40_000_000
	defaultConvertTimeoutSec = 20
	defaultJPEGQuality       = 85
)

var (
	nativeImageFormats = map[string]bool{
		"png": true, "jpeg": true, "gif": true, "webp": true,
	}
	targetImageFormats = map[string]bool{
		"tiff": true, "svg": true, "avif": true, "heic": true, "heif": true,
		"bmp": true, "jp2": true, "ico": true, "tga": true,
	}
	formatByMIME = map[string]string{
		"image/png": "png", "image/jpeg": "jpeg", "image/jpg": "jpeg",
		"image/gif": "gif", "image/webp": "webp",
		"image/tiff": "tiff", "image/tif": "tiff",
		"image/svg+xml": "svg", "image/svg": "svg",
		"image/avif": "avif",
		"image/heic": "heic", "image/heif": "heic",
		"image/bmp": "bmp", "image/x-ms-bmp": "bmp", "image/x-bmp": "bmp",
		"image/jp2": "jp2", "image/jpeg2000": "jp2", "image/jpx": "jp2",
		"image/x-icon": "ico", "image/vnd.microsoft.icon": "ico", "image/ico": "ico",
		"image/x-tga": "tga", "image/tga": "tga",
	}
	mimeByFormat = map[string]string{
		"png": "image/png", "jpeg": "image/jpeg", "gif": "image/gif",
		"webp": "image/webp", "tiff": "image/tiff", "svg": "image/svg+xml",
		"avif": "image/avif", "heic": "image/heic", "bmp": "image/bmp",
		"jp2": "image/jp2", "ico": "image/x-icon", "tga": "image/x-tga",
	}
	extByFormat = map[string]string{
		"png": "png", "jpeg": "jpg", "gif": "gif", "webp": "webp",
		"tiff": "tiff", "svg": "svg", "avif": "avif", "heic": "heic",
		"bmp": "bmp", "jp2": "jp2", "ico": "ico", "tga": "tga",
	}

	pngMagic = []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a}
	jp2Magic = []byte{0x00, 0x00, 0x00, 0x0c, 0x6a, 0x50, 0x20, 0x20, 0x0d, 0x0a, 0x87, 0x0a}
	tgaFoot  = []byte{'T', 'R', 'U', 'E', 'V', 'I', 'S', 'I', 'O', 'N', '-', 'X', 'F', 'I', 'L', 'E', '.', 0x00}

	imageConvertSemOnce sync.Once
	imageConvertSem     chan struct{}
)

// ImageConversionError is returned when an unsupported vision image cannot be
// transcoded (mapped to HTTP 415 Unsupported Media Type).
type ImageConversionError struct {
	Src    string
	Dst    string
	Reason string
}

func (e *ImageConversionError) Error() string {
	return fmt.Sprintf("unsupported_image_conversion: %s -> %s (%s)", e.Src, e.Dst, e.Reason)
}

func acquireConvertSlot() func() {
	imageConvertSemOnce.Do(func() {
		conc := 2
		if raw := strings.TrimSpace(os.Getenv("IMAGE_CONVERT_CONCURRENCY")); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil && n >= 1 && n <= 16 {
				conc = n
			}
		}
		imageConvertSem = make(chan struct{}, conc)
	})
	imageConvertSem <- struct{}{}
	return func() { <-imageConvertSem }
}

func maxImageInputBytes() int {
	if raw := strings.TrimSpace(os.Getenv("IMAGE_CONVERT_MAX_BYTES")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			return n
		}
	}
	return defaultMaxImageBytes
}

func maxImagePixels() int64 {
	if raw := strings.TrimSpace(os.Getenv("IMAGE_CONVERT_MAX_PIXELS")); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n > 0 {
			return n
		}
	}
	return defaultMaxImagePixels
}

func imageConvertTimeout() time.Duration {
	if raw := strings.TrimSpace(os.Getenv("IMAGE_CONVERT_TIMEOUT")); raw != "" {
		if f, err := strconv.ParseFloat(raw, 64); err == nil && f > 0 {
			return time.Duration(f * float64(time.Second))
		}
	}
	return defaultConvertTimeoutSec * time.Second
}

func imageJPEGQuality() int {
	if raw := strings.TrimSpace(os.Getenv("IMAGE_CONVERT_JPEG_QUALITY")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 10 && n <= 100 {
			return n
		}
	}
	return defaultJPEGQuality
}

// ResolveImageFormatPolicy resolves off/png/jpeg/auto (env IMAGE_FORMAT_POLICY wins).
func ResolveImageFormatPolicy(settingVal string) string {
	raw := strings.TrimSpace(os.Getenv("IMAGE_FORMAT_POLICY"))
	if raw == "" {
		raw = strings.TrimSpace(settingVal)
	}
	switch strings.ToLower(raw) {
	case "off", "png", "jpeg", "auto":
		return strings.ToLower(raw)
	default:
		return DefaultImageFormatPolicy
	}
}

// FormatFromMIME maps a MIME type to a normalized short image format identifier.
func FormatFromMIME(mime string) string {
	base := strings.ToLower(strings.TrimSpace(strings.Split(mime, ";")[0]))
	return formatByMIME[base]
}

// SniffImageFormat detects the real image format from magic bytes, using
// declaredMIME only to break ties (matching v2.4.5 wb_image_format.sniff_format).
func SniffImageFormat(data []byte, declaredMIME string) string {
	if len(data) == 0 {
		return FormatFromMIME(declaredMIME)
	}
	if len(data) >= 8 && bytes.Equal(data[:8], pngMagic) {
		return "png"
	}
	if len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff {
		return "jpeg"
	}
	if len(data) >= 6 && (bytes.Equal(data[:6], []byte("GIF87a")) || bytes.Equal(data[:6], []byte("GIF89a"))) {
		return "gif"
	}
	if len(data) >= 12 && bytes.Equal(data[:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")) {
		return "webp"
	}
	if len(data) >= 2 && data[0] == 'B' && data[1] == 'M' {
		return "bmp"
	}
	if len(data) >= 4 && (bytes.Equal(data[:4], []byte{'I', 'I', '*', 0x00}) || bytes.Equal(data[:4], []byte{'M', 'M', 0x00, '*'})) {
		return "tiff"
	}
	if len(data) >= 12 && bytes.Equal(data[:12], jp2Magic) {
		return "jp2"
	}
	if len(data) >= 4 && bytes.Equal(data[:4], []byte{0x00, 0x00, 0x01, 0x00}) {
		return "ico"
	}
	if len(data) >= 12 && bytes.Equal(data[4:8], []byte("ftyp")) {
		brand := strings.ToLower(string(data[8:12]))
		switch brand {
		case "avif", "avis":
			return "avif"
		case "heic", "heix", "hevc", "hevx", "heim", "heis", "hevm", "hevs", "mif1", "msf1":
			return "heic"
		}
	}
	headLen := len(data)
	if headLen > 1024 {
		headLen = 1024
	}
	text := strings.ToLower(string(bytes.TrimLeft(bytes.TrimPrefix(data[:headLen], []byte{0xEF, 0xBB, 0xBF}), " \t\r\n")))
	if strings.HasPrefix(text, "<?xml") || strings.HasPrefix(text, "<svg") || strings.Contains(text, "<svg") {
		return "svg"
	}
	if len(data) >= 18 && bytes.Equal(data[len(data)-18:], tgaFoot) {
		return "tga"
	}
	declared := FormatFromMIME(declaredMIME)
	if declared == "tga" && len(data) >= 18 {
		return "tga"
	}
	return declared
}

// ConvertImageBytes inspects raw image bytes and transcodes unsupported formats
// to PNG or JPEG according to policy (off/png/jpeg/auto). Native formats
// (png/jpeg/gif/webp) are returned untouched with changed=false.
func ConvertImageBytes(data []byte, declaredMIME, policy string) (outBytes []byte, outMIME string, changed bool, err error) {
	pol := ResolveImageFormatPolicy(policy)
	src := SniffImageFormat(data, declaredMIME)
	if pol == "off" || src == "" || nativeImageFormats[src] || !targetImageFormats[src] {
		if src != "" && mimeByFormat[src] != "" {
			return data, mimeByFormat[src], false, nil
		}
		return data, declaredMIME, false, nil
	}
	maxBytes := maxImageInputBytes()
	if len(data) > maxBytes {
		return nil, "", false, &ImageConversionError{
			Src:    src,
			Dst:    pol,
			Reason: fmt.Sprintf("input exceeds %d bytes", maxBytes),
		}
	}

	dst := pol
	if dst == "auto" {
		switch src {
		case "heic", "heif", "avif":
			dst = "jpeg"
		default:
			dst = "png"
		}
	}

	// Pure-Go fast path for uncompressed BMP (24-bit, 32-bit, 8-bit paletted).
	if src == "bmp" {
		if img, ok, berr := decodeBMPPureGo(data, maxImagePixels()); berr != nil {
			return nil, "", false, &ImageConversionError{Src: src, Dst: dst, Reason: berr.Error()}
		} else if ok {
			encoded, eerr := encodeImage(img, dst)
			if eerr != nil {
				return nil, "", false, &ImageConversionError{Src: src, Dst: dst, Reason: eerr.Error()}
			}
			return encoded, mimeByFormat[dst], true, nil
		}
	}

	// External converter path: prefer ImageMagick (magick/convert), fallback to ffmpeg.
	release := acquireConvertSlot()
	defer release()

	out, cerr := convertWithExternalTool(data, src, dst)
	if cerr != nil {
		return nil, "", false, &ImageConversionError{Src: src, Dst: dst, Reason: cerr.Error()}
	}
	return out, mimeByFormat[dst], true, nil
}

func encodeImage(img image.Image, dst string) ([]byte, error) {
	var buf bytes.Buffer
	if dst == "jpeg" {
		// Composite onto white background so transparent inputs never turn black.
		b := img.Bounds()
		flat := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
		white := color.RGBA{255, 255, 255, 255}
		for y := 0; y < b.Dy(); y++ {
			for x := 0; x < b.Dx(); x++ {
				r, g, bl, a := img.At(b.Min.X+x, b.Min.Y+y).RGBA()
				if a == 0xffff {
					flat.SetRGBA(x, y, color.RGBA{uint8(r >> 8), uint8(g >> 8), uint8(bl >> 8), 255})
				} else if a == 0 {
					flat.SetRGBA(x, y, white)
				} else {
					alpha := float64(a) / 65535.0
					inv := 1.0 - alpha
					flat.SetRGBA(x, y, color.RGBA{
						uint8(float64(r>>8)*alpha + 255.0*inv),
						uint8(float64(g>>8)*alpha + 255.0*inv),
						uint8(float64(bl>>8)*alpha + 255.0*inv),
						255,
					})
				}
			}
		}
		if err := jpeg.Encode(&buf, flat, &jpeg.Options{Quality: imageJPEGQuality()}); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	}
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// decodeBMPPureGo decodes standard uncompressed Windows BMP (8/24/32-bit BI_RGB)
// purely in Go with pixel-bomb protection. Returns (nil, false, nil) if BMP uses
// an exotic compression so the external converter can try.
func decodeBMPPureGo(data []byte, maxPix int64) (image.Image, bool, error) {
	if len(data) < 54 || data[0] != 'B' || data[1] != 'M' {
		return nil, false, nil
	}
	pixelOffset := int(binary.LittleEndian.Uint32(data[10:14]))
	dibSize := int(binary.LittleEndian.Uint32(data[14:18]))
	if dibSize < 40 || pixelOffset < 14+dibSize || pixelOffset >= len(data) {
		return nil, false, nil
	}
	w := int(int32(binary.LittleEndian.Uint32(data[18:22])))
	hSigned := int(int32(binary.LittleEndian.Uint32(data[22:26])))
	planes := int(binary.LittleEndian.Uint16(data[26:28]))
	bpp := int(binary.LittleEndian.Uint16(data[28:30]))
	comp := int(binary.LittleEndian.Uint32(data[30:34]))
	if w <= 0 || hSigned == 0 || planes != 1 || comp != 0 {
		return nil, false, nil
	}
	topDown := hSigned < 0
	h := hSigned
	if h < 0 {
		h = -h
	}
	if int64(w)*int64(h) > maxPix {
		return nil, false, fmt.Errorf("pixels (%dx%d) exceed %d", w, h, maxPix)
	}
	if bpp != 24 && bpp != 32 && bpp != 8 {
		return nil, false, nil
	}

	rowStride := ((bpp*w + 31) / 32) * 4
	if pixelOffset+rowStride*h > len(data) {
		return nil, false, fmt.Errorf("truncated BMP pixel data")
	}

	var palette []color.RGBA
	if bpp == 8 {
		palOff := 14 + dibSize
		palEntries := (pixelOffset - palOff) / 4
		if palEntries <= 0 {
			return nil, false, fmt.Errorf("missing BMP palette")
		}
		palette = make([]color.RGBA, palEntries)
		for i := 0; i < palEntries; i++ {
			p := palOff + i*4
			palette[i] = color.RGBA{R: data[p+2], G: data[p+1], B: data[p], A: 255}
		}
	}

	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for row := 0; row < h; row++ {
		srcY := row
		if !topDown {
			srcY = h - 1 - row
		}
		srcOff := pixelOffset + srcY*rowStride
		dstRow := row * img.Stride
		switch bpp {
		case 24:
			for x := 0; x < w; x++ {
				p := srcOff + x*3
				d := dstRow + x*4
				img.Pix[d] = data[p+2]
				img.Pix[d+1] = data[p+1]
				img.Pix[d+2] = data[p]
				img.Pix[d+3] = 255
			}
		case 32:
			hasNonZeroAlpha := false
			for x := 0; x < w; x++ {
				if data[srcOff+x*4+3] != 0 {
					hasNonZeroAlpha = true
					break
				}
			}
			for x := 0; x < w; x++ {
				p := srcOff + x*4
				d := dstRow + x*4
				img.Pix[d] = data[p+2]
				img.Pix[d+1] = data[p+1]
				img.Pix[d+2] = data[p]
				if hasNonZeroAlpha {
					img.Pix[d+3] = data[p+3]
				} else {
					img.Pix[d+3] = 255
				}
			}
		case 8:
			for x := 0; x < w; x++ {
				idx := int(data[srcOff+x])
				d := dstRow + x*4
				if idx < len(palette) {
					c := palette[idx]
					img.Pix[d], img.Pix[d+1], img.Pix[d+2], img.Pix[d+3] = c.R, c.G, c.B, c.A
				} else {
					img.Pix[d+3] = 255
				}
			}
		}
	}
	return img, true, nil
}

func convertWithExternalTool(data []byte, src, dst string) ([]byte, error) {
	tmpDir, err := os.MkdirTemp("", "wb-imgconv-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpDir)

	srcExt := extByFormat[src]
	if srcExt == "" {
		srcExt = "bin"
	}
	dstExt := extByFormat[dst]
	if dstExt == "" {
		dstExt = "png"
	}
	inPath := filepath.Join(tmpDir, "in."+srcExt)
	outPath := filepath.Join(tmpDir, "out."+dstExt)
	if err := os.WriteFile(inPath, data, 0o600); err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), imageConvertTimeout())
	defer cancel()

	// Prefer ImageMagick (magick or convert) with resource limits against decompression bombs.
	magickBin := ""
	if bin, err := exec.LookPath("magick"); err == nil {
		magickBin = bin
	} else if bin, err := exec.LookPath("convert"); err == nil {
		magickBin = bin
	}
	if magickBin != "" {
		args := []string{
			"-limit", "memory", "256MiB",
			"-limit", "map", "256MiB",
			"-limit", "width", "16384",
			"-limit", "height", "16384",
			inPath + "[0]",
		}
		if dst == "jpeg" {
			args = append(args, "-background", "white", "-alpha", "remove", "-alpha", "off", "-quality", strconv.Itoa(imageJPEGQuality()))
		}
		args = append(args, outPath)
		cmd := exec.CommandContext(ctx, magickBin, args...)
		if outMsg, err := cmd.CombinedOutput(); err == nil {
			converted, rerr := os.ReadFile(outPath)
			if rerr == nil && len(converted) > 0 {
				return converted, nil
			}
		} else if _, fErr := exec.LookPath("ffmpeg"); fErr != nil {
			return nil, fmt.Errorf("imagemagick failed: %s", strings.TrimSpace(string(outMsg)))
		}
	}

	if ffmpegBin, err := exec.LookPath("ffmpeg"); err == nil {
		args := []string{"-y", "-loglevel", "error", "-i", inPath, "-frames:v", "1"}
		if dst == "jpeg" {
			args = append(args, "-q:v", "3")
		}
		args = append(args, outPath)
		cmd := exec.CommandContext(ctx, ffmpegBin, args...)
		if outMsg, err := cmd.CombinedOutput(); err != nil {
			return nil, fmt.Errorf("ffmpeg failed: %s", strings.TrimSpace(string(outMsg)))
		}
		converted, rerr := os.ReadFile(outPath)
		if rerr == nil && len(converted) > 0 {
			return converted, nil
		}
	}

	return nil, fmt.Errorf("no image converter (magick/convert/ffmpeg) available for %s", src)
}

// NormalizeDataURL transcodes a data:image/...;base64,... URL when required by policy.
func NormalizeDataURL(rawURL, policy string) (string, bool, error) {
	if !strings.HasPrefix(rawURL, "data:") {
		return rawURL, false, nil
	}
	comma := strings.IndexByte(rawURL, ',')
	if comma < 0 {
		return rawURL, false, nil
	}
	meta := rawURL[5:comma]
	if !strings.Contains(strings.ToLower(meta), ";base64") {
		return rawURL, false, nil
	}
	declaredMIME := strings.TrimSpace(strings.Split(meta, ";")[0])
	b64Part := strings.TrimSpace(rawURL[comma+1:])
	decoded, err := base64.StdEncoding.DecodeString(b64Part)
	if err != nil {
		decoded, err = base64.RawStdEncoding.DecodeString(b64Part)
		if err != nil {
			return rawURL, false, nil
		}
	}
	outBytes, outMIME, changed, err := ConvertImageBytes(decoded, declaredMIME, policy)
	if err != nil {
		return "", false, err
	}
	if !changed {
		return rawURL, false, nil
	}
	return "data:" + outMIME + ";base64," + base64.StdEncoding.EncodeToString(outBytes), true, nil
}

// NormalizeVisionImages walks OpenAI Chat, OpenAI Responses, and Anthropic Messages
// payloads in-place to convert unsupported inline base64 vision images (BMP/TIFF/SVG/
// AVIF/HEIC/JP2/ICO/TGA) to PNG/JPEG according to policy (v2.4.5 PR #84).
func NormalizeVisionImages(payload map[string]any, policy string) error {
	if payload == nil || ResolveImageFormatPolicy(policy) == "off" {
		return nil
	}
	if msgs, ok := payload["messages"].([]any); ok {
		for _, m := range msgs {
			mm, ok := m.(map[string]any)
			if !ok {
				continue
			}
			if parts, ok := mm["content"].([]any); ok {
				if err := normalizeContentParts(parts, policy); err != nil {
					return err
				}
			}
		}
	}
	if input, ok := payload["input"].([]any); ok {
		for _, item := range input {
			im, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if err := normalizeContentPart(im, policy); err != nil {
				return err
			}
			if parts, ok := im["content"].([]any); ok {
				if err := normalizeContentParts(parts, policy); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func normalizeContentParts(parts []any, policy string) error {
	for _, part := range parts {
		pm, ok := part.(map[string]any)
		if !ok {
			continue
		}
		if err := normalizeContentPart(pm, policy); err != nil {
			return err
		}
	}
	return nil
}

func normalizeContentPart(pm map[string]any, policy string) error {
	typ, _ := pm["type"].(string)
	switch typ {
	case "image_url", "input_image":
		switch iu := pm["image_url"].(type) {
		case string:
			newURL, changed, err := NormalizeDataURL(iu, policy)
			if err != nil {
				return err
			}
			if changed {
				pm["image_url"] = newURL
			}
		case map[string]any:
			if u, ok := iu["url"].(string); ok {
				newURL, changed, err := NormalizeDataURL(u, policy)
				if err != nil {
					return err
				}
				if changed {
					iu["url"] = newURL
				}
			}
		}
	case "image":
		// Anthropic Messages image block: {"type":"image","source":{"type":"base64","media_type":"...","data":"..."}}
		if src, ok := pm["source"].(map[string]any); ok && src["type"] == "base64" {
			mediaType, _ := src["media_type"].(string)
			b64Data, _ := src["data"].(string)
			if b64Data == "" {
				return nil
			}
			decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64Data))
			if err != nil {
				decoded, err = base64.RawStdEncoding.DecodeString(strings.TrimSpace(b64Data))
				if err != nil {
					return nil
				}
			}
			outBytes, outMIME, changed, err := ConvertImageBytes(decoded, mediaType, policy)
			if err != nil {
				return err
			}
			if changed {
				src["media_type"] = outMIME
				src["data"] = base64.StdEncoding.EncodeToString(outBytes)
			}
		}
	}
	return nil
}
