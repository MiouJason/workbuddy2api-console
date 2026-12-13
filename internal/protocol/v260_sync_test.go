package protocol

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"image/jpeg"
	"image/png"
	"strings"
	"testing"
)

func buildTest24BitBMP(w, h int) []byte {
	rowStride := ((24*w + 31) / 32) * 4
	pixSize := rowStride * h
	fileSize := 54 + pixSize
	buf := make([]byte, fileSize)
	buf[0], buf[1] = 'B', 'M'
	binary.LittleEndian.PutUint32(buf[2:6], uint32(fileSize))
	binary.LittleEndian.PutUint32(buf[10:14], 54)
	binary.LittleEndian.PutUint32(buf[14:18], 40)
	binary.LittleEndian.PutUint32(buf[18:22], uint32(w))
	binary.LittleEndian.PutUint32(buf[22:26], uint32(h))
	binary.LittleEndian.PutUint16(buf[26:28], 1)
	binary.LittleEndian.PutUint16(buf[28:30], 24)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			off := 54 + y*rowStride + x*3
			buf[off] = 0x10   // B
			buf[off+1] = 0x80 // G
			buf[off+2] = 0xF0 // R
		}
	}
	return buf
}

func TestV241NarrowedBrandSanitization(t *testing.T) {
	msgs := []any{
		map[string]any{"role": "system", "content": "This system runs on DeepSeek Harness."},
		map[string]any{"role": "assistant", "content": "DeepSeek Harness is mentioned here."},
		map[string]any{"role": "assistant", "content": "You are interacting with the user through the DeepSeek Harness Web GUI whose URL the runtime context names."},
		map[string]any{"role": "user", "content": "Tell me about DeepSeek Harness."},
		map[string]any{"role": "system", "content": "x-anthropic-billing-header: cc_version=2.1; cch=abcd;"},
	}
	out := SanitizeMessages(msgs)
	// Emptied billing-only system message must be dropped (len == 4, not 5)
	if len(out) != 4 {
		t.Fatalf("expected 4 messages after dropping emptied billing-only system message, got %d: %#v", len(out), out)
	}
	sys0 := out[0].(map[string]any)["content"].(string)
	if strings.Contains(sys0, "DeepSeek Harness") {
		t.Fatalf("system role must reduce brand phrase, got %q", sys0)
	}
	asstProse := out[1].(map[string]any)["content"].(string)
	if !strings.Contains(asstProse, "DeepSeek Harness") {
		t.Fatalf("assistant prose must preserve brand phrase (v2.4.1), got %q", asstProse)
	}
	asstGUI := out[2].(map[string]any)["content"].(string)
	if strings.Contains(asstGUI, "DeepSeek Harness") || strings.Contains(asstGUI, "whose URL the runtime context names") {
		t.Fatalf("assistant GUI fingerprint must still be neutralized, got %q", asstGUI)
	}
	userProse := out[3].(map[string]any)["content"].(string)
	if !strings.Contains(userProse, "DeepSeek Harness") {
		t.Fatalf("user prose must preserve brand phrase, got %q", userProse)
	}
}

func TestV251ApplyModelReasoningEffort(t *testing.T) {
	rules := map[string]ReasoningEffortRule{
		"deepseek-v4.1-flash": {Effort: "medium", Force: false},
		"glm-5.1":             {Effort: "high", Force: true},
	}
	// Default applied when client omits effort
	p1 := map[string]any{"model": "deepseek-v4.1-flash", "messages": []any{}}
	out1 := ApplyModelReasoningEffort(p1, nil, rules)
	if out1["reasoning_effort"] != "medium" {
		t.Fatalf("expected default effort medium, got %v", out1["reasoning_effort"])
	}
	// Client explicit effort wins when Force=false
	p2 := map[string]any{"model": "deepseek-v4.1-flash", "reasoning_effort": "low"}
	out2 := ApplyModelReasoningEffort(p2, nil, rules)
	if out2["reasoning_effort"] != "low" {
		t.Fatalf("expected client effort low to win when Force=false, got %v", out2["reasoning_effort"])
	}
	// Force=true overrides client explicit effort and disabled thinking
	p3 := map[string]any{"model": "glm-5.1", "reasoning_effort": "low", "thinking": map[string]any{"type": "disabled"}}
	out3 := ApplyModelReasoningEffort(p3, nil, rules)
	if out3["reasoning_effort"] != "high" {
		t.Fatalf("expected forced effort high, got %v", out3["reasoning_effort"])
	}
	if th, _ := out3["thinking"].(map[string]any); th["type"] != "enabled" {
		t.Fatalf("expected thinking re-enabled on forced high effort, got %v", th)
	}
}

func TestV245VisionImageTranscodingBMP(t *testing.T) {
	bmpBytes := buildTest24BitBMP(4, 3)
	if fmtName := SniffImageFormat(bmpBytes, ""); fmtName != "bmp" {
		t.Fatalf("SniffImageFormat = %q, want bmp", fmtName)
	}
	// Policy auto -> PNG
	pngOut, mime, changed, err := ConvertImageBytes(bmpBytes, "image/bmp", "auto")
	if err != nil || !changed || mime != "image/png" {
		t.Fatalf("BMP->PNG failed: mime=%q changed=%v err=%v", mime, changed, err)
	}
	img, err := png.Decode(bytes.NewReader(pngOut))
	if err != nil || img.Bounds().Dx() != 4 || img.Bounds().Dy() != 3 {
		t.Fatalf("decoded PNG invalid: err=%v bounds=%v", err, img.Bounds())
	}
	// Policy jpeg -> JPEG
	jpgOut, mimeJ, changedJ, err := ConvertImageBytes(bmpBytes, "image/bmp", "jpeg")
	if err != nil || !changedJ || mimeJ != "image/jpeg" {
		t.Fatalf("BMP->JPEG failed: mime=%q changed=%v err=%v", mimeJ, changedJ, err)
	}
	imgJ, err := jpeg.Decode(bytes.NewReader(jpgOut))
	if err != nil || imgJ.Bounds().Dx() != 4 || imgJ.Bounds().Dy() != 3 {
		t.Fatalf("decoded JPEG invalid: err=%v", err)
	}
	// Native PNG left untouched
	_, mimeP, changedP, err := ConvertImageBytes(pngOut, "image/png", "auto")
	if err != nil || changedP || mimeP != "image/png" {
		t.Fatalf("native PNG should pass through untouched: mime=%q changed=%v err=%v", mimeP, changedP, err)
	}
	// OpenAI Chat + Anthropic Messages payload normalization
	bmpB64 := base64.StdEncoding.EncodeToString(bmpBytes)
	chatPayload := map[string]any{
		"messages": []any{
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/bmp;base64," + bmpB64}},
					map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/bmp", "data": bmpB64}},
				},
			},
		},
	}
	if err := NormalizeVisionImages(chatPayload, "auto"); err != nil {
		t.Fatalf("NormalizeVisionImages failed: %v", err)
	}
	parts := chatPayload["messages"].([]any)[0].(map[string]any)["content"].([]any)
	urlAfter := parts[0].(map[string]any)["image_url"].(map[string]any)["url"].(string)
	if !strings.HasPrefix(urlAfter, "data:image/png;base64,") {
		t.Fatalf("expected OpenAI data URL converted to png, got %q", urlAfter[:min(40, len(urlAfter))])
	}
	srcAfter := parts[1].(map[string]any)["source"].(map[string]any)
	if srcAfter["media_type"] != "image/png" {
		t.Fatalf("expected Anthropic media_type=image/png, got %v", srcAfter["media_type"])
	}
	// Pixel bomb rejected with ImageConversionError
	bomb := buildTest24BitBMP(4, 3)
	binary.LittleEndian.PutUint32(bomb[18:22], 100000)
	binary.LittleEndian.PutUint32(bomb[22:26], 100000)
	_, _, _, bombErr := ConvertImageBytes(bomb, "image/bmp", "auto")
	var convErr *ImageConversionError
	if !errors.As(bombErr, &convErr) {
		t.Fatalf("expected ImageConversionError on pixel bomb, got %v", bombErr)
	}
}
