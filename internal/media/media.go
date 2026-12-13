package media

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"workbuddy2api-go/internal/account"
	"workbuddy2api-go/internal/identity"
	"workbuddy2api-go/internal/protocol"
	"workbuddy2api-go/internal/upstream"
	"workbuddy2api-go/internal/usage"
)

// Media capability tags matching wb_media.py.
const (
	TagTextToImage = "text-to-image"
	TagImageToImage = "image-to-image"
	TagTextToVideo = "text-to-video"
	TagImageToVideo = "image-to-video"
)

// Upstream media endpoints matching wb_media_client.py.
const (
	ConfigPath           = "/v3/config"
	ImageGenerationsPath = "/v2/images/generations"
	ImageEditsPath       = "/v2/images/edits"
	VideoGenerationsPath = "/v2/videos/generations"
	VideoTasksPath       = "/v2/videos/tasks"
)

// Limits and defaults matching wb_media.py and wb_proxy.py.
const (
	ImageMaxPixels           = 4 * 1024 * 1024
	MaxInputImageBytes       = 8 * 1024 * 1024
	DefaultImageSize         = "1024x1024"
	DefaultVideoSeconds      = 5
	DefaultVideoAspectRatio  = "16:9"
	DefaultPromptLimit       = 2500
	MediaMaxPayloadBytes     = 24 * 1024 * 1024
	MediaRotateMax           = 3
	DefaultMediaSlots        = 4
	CostImageEstimate        = 6.0
	CostVideoPerSecCeiling   = 26.0

	ImageTimeout             = 180 * time.Second
	VideoSubmitTimeout       = 60 * time.Second
	VideoPollRequestTimeout  = 60 * time.Second
	VideoDownloadTimeout     = 120 * time.Second
	ConfigTimeout            = 15 * time.Second
	InputImageTimeout        = 30 * time.Second
)

// Stable MediaError codes matching wb_media.py.
const (
	CodeInvalidArgs  = "INVALID_ARGS"
	CodeNoMediaModel = "NO_MEDIA_MODEL"
	CodeNoRoute      = "NO_ROUTE"
	CodeAuth         = "AUTH"
	CodeNoCredit     = "NO_CREDIT"
	CodeRateLimit    = "RATE_LIMIT"
	CodeRejected     = "REJECTED"
	CodeUpstream     = "UPSTREAM"
	CodeEmptyResult  = "EMPTY_RESULT"
	CodeQueueFull    = "QUEUE_FULL"
	CodeAccountLost  = "ACCOUNT_LOST"
)

var (
	allMediaTags = []string{
		TagTextToImage,
		TagImageToImage,
		TagTextToVideo,
		TagImageToVideo,
	}

	videoAspectRatios = []string{"16:9", "9:16", "1:1"}

	resolutionLadder = map[string]int{
		"480P":  480,
		"720P":  720,
		"768P":  768,
		"1080P": 1080,
		"2K":    1440,
		"1440P": 1440,
		"4K":    2160,
	}

	sizePattern       = regexp.MustCompile(`^(\d{2,5})\s*[xX×*]\s*(\d{2,5})$`)
	dataURLPattern    = regexp.MustCompile(`(?s)^data:([^;,]+);base64,(.+)$`)
	secondsRangeRe    = regexp.MustCompile(`(?i)supported\s+range\s*:\s*(\d+(?:\.\d+)?)\s*(?:-|–|—|~|to)\s*(\d+(?:\.\d+)?)`)
	safeFilenameRe    = regexp.MustCompile(`[^A-Za-z0-9._-]+`)
	mimeByExtension   = map[string]string{
		".png":  "image/png",
		".jpg":  "image/jpeg",
		".jpeg": "image/jpeg",
		".gif":  "image/gif",
		".webp": "image/webp",
		".bmp":  "image/bmp",
	}
)

// MediaError carries a stable error code used by retry/cooldown and HTTP status mapping.
type MediaError struct {
	Code    string
	Message string
	Status  int
	Detail  string
}

func (e *MediaError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

// MediaConfig holds media subsystem settings loaded from accounts/settings.json's
// "media" section.
type MediaConfig struct {
	Enabled            bool   `json:"enabled"`
	Realm              string `json:"realm"`
	Identity           string `json:"identity"`
	ImageMaxPerMinute  int    `json:"image_max_per_minute"`
	VideoMaxDuration   int    `json:"video_max_duration"`
	DailyCreditsPerKey int    `json:"daily_credits_per_key"`
	VideoConcurrency   int    `json:"video_concurrency"`
}

// DefaultMediaConfig returns the fail-closed defaults matching wb_settings.MEDIA_DEFAULTS.
func DefaultMediaConfig() MediaConfig {
	return MediaConfig{
		Enabled:            false,
		Realm:              "cn",
		Identity:           identity.ProductDesktop,
		ImageMaxPerMinute:  6,
		VideoMaxDuration:   15,
		DailyCreditsPerKey: 0,
		VideoConcurrency:   DefaultVideoConcurrency,
	}
}

// LoadMediaConfig reads and validates the "media" section of accountsDir/settings.json.
// Honors WB_MEDIA_ENABLED=1 as an override for Enabled (matching wb_settings.media_config).
func LoadMediaConfig(accountsDir string) MediaConfig {
	cfg := DefaultMediaConfig()
	if accountsDir != "" {
		settingsPath := filepath.Join(accountsDir, "settings.json")
		if data, err := os.ReadFile(settingsPath); err == nil {
			var root map[string]json.RawMessage
			if json.Unmarshal(data, &root) == nil {
				if rawMedia, ok := root["media"]; ok && len(rawMedia) > 0 {
					cfg = ParseMediaConfig(rawMedia)
				}
			}
		}
	}
	if strings.TrimSpace(os.Getenv("WB_MEDIA_ENABLED")) == "1" {
		cfg.Enabled = true
	}
	return cfg
}

// ParseMediaConfig parses a JSON object representing settings.json's "media" section,
// falling back to safe defaults for any invalid or out-of-range values.
func ParseMediaConfig(raw []byte) MediaConfig {
	cfg := DefaultMediaConfig()
	if len(raw) == 0 {
		return cfg
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return cfg
	}

	if v, ok := obj["enabled"]; ok {
		var b bool
		if json.Unmarshal(v, &b) == nil {
			cfg.Enabled = b
		}
	}
	if v, ok := obj["realm"]; ok {
		var s string
		if json.Unmarshal(v, &s) == nil {
			s = strings.ToLower(strings.TrimSpace(s))
			if s == "cn" || s == "intl" {
				cfg.Realm = s
			}
		}
	}
	if v, ok := obj["identity"]; ok {
		var s string
		if json.Unmarshal(v, &s) == nil {
			switch strings.ToLower(strings.TrimSpace(s)) {
			case "cli", "codebuddy":
				cfg.Identity = identity.ProductCLI
			case "workbuddy", "desktop", "wb":
				cfg.Identity = identity.ProductDesktop
			}
		}
	}
	if n, ok := parseStrictIntJSON(obj["image_max_per_minute"]); ok && n >= 1 && n <= 60 {
		cfg.ImageMaxPerMinute = n
	}
	// Support both Go name ("video_max_duration") and Python name ("video_max_seconds").
	if n, ok := parseStrictIntJSON(obj["video_max_duration"]); ok && n >= 1 && n <= 60 {
		cfg.VideoMaxDuration = n
	} else if n, ok := parseStrictIntJSON(obj["video_max_seconds"]); ok && n >= 1 && n <= 60 {
		cfg.VideoMaxDuration = n
	}
	if n, ok := parseStrictIntJSON(obj["daily_credits_per_key"]); ok && n >= 0 && n <= 100000 {
		cfg.DailyCreditsPerKey = n
	}
	if n, ok := parseStrictIntJSON(obj["video_concurrency"]); ok && n >= 1 && n <= 8 {
		cfg.VideoConcurrency = n
	}
	return cfg
}

// MediaHeaderOpts configures outbound media headers matching wb_accounts.py purpose=="media".
type MediaHeaderOpts struct {
	Account        account.AccountSnapshot
	MediaIdentity  string // "workbuddy"/"desktop" or "cli"; empty inherits Account.Product
	PrivateData    string
	DeviceToken    string
	Versions       map[string]string
}

// BuildMediaHeaders constructs the exact outbound HTTP headers for media requests
// matching wb_accounts.py Account.headers(purpose="media", media_identity=...) byte-for-byte:
//   - Content-Type: application/json
//   - Accept: application/json, text/plain, */*
//   - X-Requested-With: XMLHttpRequest
//   - identity.BuildChatHeaders(...) fields for the resolved product (workbuddy or cli)
//   - X-Enterprise-Id + X-Tenant-Id (or X-No-Enterprise-Id: 1 when EnterpriseID is empty)
//   - X-Product: SaaS (for cn)
//   - X-API-Key (for static API keys)
//   - X-Device-Token (CN non-CLI only)
//   - NO Origin / NO Referer / NO X-CodeBuddy-Request / NO Accept-Language
func BuildMediaHeaders(opts MediaHeaderOpts) []upstream.HeaderPair {
	acct := opts.Account
	mediaProduct := strings.TrimSpace(opts.MediaIdentity)
	if mediaProduct == "" {
		mediaProduct = acct.Product
	}
	product := identity.NormalizeProduct(mediaProduct)

	headers := make([]upstream.HeaderPair, 0, 32)
	set := func(key, value string) {
		for i := range headers {
			if headers[i].Key == key {
				headers[i].Value = value
				return
			}
		}
		headers = append(headers, upstream.HeaderPair{Key: key, Value: value})
	}

	// Exact base headers from wb_accounts.py lines 1964-1968.
	set("Content-Type", "application/json")
	set("Accept", "application/json, text/plain, */*")
	set("X-Requested-With", "XMLHttpRequest")

	// Derive identity headers via identity.BuildChatHeaders and strip chat-only
	// browser wrapper headers (Origin, Referer, X-CodeBuddy-Request, Accept-Language,
	// Accept, Content-Type, X-Requested-With, X-Device-Token, X-Device-Token-Error).
	// Media endpoints never carry Origin/Referer and preserve Accept: application/json, text/plain, */*.
	chatHeaders := identity.BuildChatHeaders(identity.ChatHeaderOpts{
		Product:      product,
		Realm:        acct.Realm,
		UID:          acct.UID,
		Token:        acct.AccessToken,
		EnterpriseID: acct.EnterpriseID,
		TenantID:     acct.EnterpriseID,
		PrivateData:  opts.PrivateData,
		Versions:     opts.Versions,
	})
	for _, h := range chatHeaders {
		switch h.Key {
		case "Content-Type", "Accept", "X-Requested-With",
			"Origin", "Referer", "X-CodeBuddy-Request", "Accept-Language",
			"X-Device-Token", "X-Device-Token-Error":
			continue
		default:
			set(h.Key, h.Value)
		}
	}

	if acct.EnterpriseID != "" {
		set("X-Enterprise-Id", acct.EnterpriseID)
		set("X-Tenant-Id", acct.EnterpriseID)
	} else {
		set("X-No-Enterprise-Id", "1")
	}

	if acct.Realm == "cn" {
		set("X-Product", "SaaS")
	}

	if acct.IsAPIKey || strings.HasPrefix(acct.AccessToken, "ck_") || strings.HasPrefix(acct.AccessToken, "pt_") {
		set("X-API-Key", acct.AccessToken)
	}

	// CN non-CLI accounts send X-Device-Token when configured.
	acctIsCLI := strings.EqualFold(acct.Product, identity.ProductCLI)
	if acct.Realm == "cn" && product != identity.ProductCLI && !acctIsCLI {
		if dt := strings.TrimSpace(opts.DeviceToken); dt != "" {
			set("X-Device-Token", dt)
		}
	}

	return headers
}

// -----------------------------------------------------------------------------
// Media catalog models & video capability descriptors
// -----------------------------------------------------------------------------

// VideoGenerationConfig mirrors upstream /v3/config entry.videoGeneration.
type VideoGenerationConfig struct {
	Resolutions                         []string `json:"resolutions,omitempty"`
	DefaultResolution                   string   `json:"defaultResolution,omitempty"`
	DefaultAspectRatio                  string   `json:"defaultAspectRatio,omitempty"`
	AudioMode                           string   `json:"audioMode,omitempty"`
	DefaultSeconds                      *int     `json:"defaultSeconds,omitempty"`
	MinSeconds                          *int     `json:"minSeconds,omitempty"`
	MaxSeconds                          *int     `json:"maxSeconds,omitempty"`
	MaxPromptLength                     *int     `json:"maxPromptLength,omitempty"`
	MaxReferenceImages                  *int     `json:"maxReferenceImages,omitempty"`
	MaxReferenceVideos                  *int     `json:"maxReferenceVideos,omitempty"`
	MaxReferenceAudios                  *int     `json:"maxReferenceAudios,omitempty"`
	MaxReferenceMaterials               *int     `json:"maxReferenceMaterials,omitempty"`
	AllowMixedReferenceMaterials        *bool    `json:"allowMixedReferenceMaterials,omitempty"`
	FramesExclusiveWithReferenceMat     *bool    `json:"framesExclusiveWithReferenceMaterials,omitempty"`
	SupportsFirstFrame                  *bool    `json:"supportsFirstFrame,omitempty"`
	SupportsFirstLastFrame              *bool    `json:"supportsFirstLastFrame,omitempty"`
	LastFrameRequiresFirstFrame         *bool    `json:"lastFrameRequiresFirstFrame,omitempty"`
	ReferenceAudioRequiresVisualMat     *bool    `json:"referenceAudioRequiresVisualMaterial,omitempty"`
	AspectRatios                        []string `json:"aspectRatios,omitempty"`
	DefaultEnableAudio                  *bool    `json:"defaultEnableAudio,omitempty"`
}

// MediaModel describes one media model extracted from /v3/config.
type MediaModel struct {
	ID                     string                 `json:"id"`
	Name                   string                 `json:"name"`
	Tags                   []string               `json:"tags"`
	VideoGeneration        *VideoGenerationConfig `json:"videoGeneration,omitempty"`
	CreditPerImage         *float64               `json:"creditPerImage,omitempty"`
	CreditPerImageMeasured *bool                  `json:"creditPerImageMeasured,omitempty"`
	CreditPerSecond        *float64               `json:"creditPerSecond,omitempty"`
	CreditPerSecondCeiling *float64               `json:"creditPerSecondCeiling,omitempty"`
}

// ExtractMediaModels extracts and deduplicates media models from a raw /v3/config payload.
func ExtractMediaModels(payload map[string]any, filterTags ...string) []MediaModel {
	if payload == nil {
		return nil
	}
	var rawModels []any
	if data, ok := payload["data"].(map[string]any); ok {
		if list, ok := data["models"].([]any); ok {
			rawModels = list
		}
	}
	if rawModels == nil {
		if list, ok := payload["models"].([]any); ok {
			rawModels = list
		}
	}
	if len(rawModels) == 0 {
		return nil
	}

	wanted := filterTags
	if len(wanted) == 0 {
		wanted = allMediaTags
	}
	wantedSet := make(map[string]bool, len(wanted))
	for _, t := range wanted {
		if t != "" {
			wantedSet[t] = true
		}
	}

	out := make([]MediaModel, 0)
	seen := make(map[string]bool)
	for _, item := range rawModels {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		id := asNonEmptyString(entry["id"])
		if id == "" || seen[id] {
			continue
		}
		tags := asStringList(entry["tags"])
		if len(tags) == 0 {
			continue
		}
		matched := false
		for _, t := range tags {
			if wantedSet[t] {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		seen[id] = true
		name := asNonEmptyString(entry["name"])
		if name == "" {
			name = id
		}
		m := MediaModel{
			ID:              id,
			Name:            name,
			Tags:            tags,
			VideoGeneration: readVideoGeneration(entry["videoGeneration"]),
		}
		out = append(out, m)
	}
	return out
}

func readVideoGeneration(raw any) *VideoGenerationConfig {
	m, ok := raw.(map[string]any)
	if !ok || len(m) == 0 {
		return nil
	}
	cfg := &VideoGenerationConfig{
		Resolutions:                     asStringList(m["resolutions"]),
		DefaultResolution:               asNonEmptyString(m["defaultResolution"]),
		DefaultAspectRatio:              asNonEmptyString(m["defaultAspectRatio"]),
		AudioMode:                       asNonEmptyString(m["audioMode"]),
		DefaultSeconds:                  asIntPtr(m["defaultSeconds"]),
		MinSeconds:                      asIntPtr(m["minSeconds"]),
		MaxSeconds:                      asIntPtr(m["maxSeconds"]),
		MaxPromptLength:                 asIntPtr(m["maxPromptLength"]),
		MaxReferenceImages:              asIntPtr(m["maxReferenceImages"]),
		MaxReferenceVideos:              asIntPtr(m["maxReferenceVideos"]),
		MaxReferenceAudios:              asIntPtr(m["maxReferenceAudios"]),
		MaxReferenceMaterials:           asIntPtr(m["maxReferenceMaterials"]),
		AllowMixedReferenceMaterials:    asBoolPtr(m["allowMixedReferenceMaterials"]),
		FramesExclusiveWithReferenceMat: asBoolPtr(m["framesExclusiveWithReferenceMaterials"]),
		SupportsFirstFrame:              asBoolPtr(m["supportsFirstFrame"]),
		SupportsFirstLastFrame:          asBoolPtr(m["supportsFirstLastFrame"]),
		LastFrameRequiresFirstFrame:     asBoolPtr(m["lastFrameRequiresFirstFrame"]),
		ReferenceAudioRequiresVisualMat: asBoolPtr(m["referenceAudioRequiresVisualMaterial"]),
		AspectRatios:                    asStringList(m["aspectRatios"]),
		DefaultEnableAudio:              asBoolPtr(m["defaultEnableAudio"]),
	}
	return cfg
}

// PickModel selects the requested model (if specified and matching tag) or the
// first model carrying tag.
func PickModel(models []MediaModel, requested, tag string) (*MediaModel, error) {
	var group []MediaModel
	for _, m := range models {
		for _, t := range m.Tags {
			if t == tag {
				group = append(group, m)
				break
			}
		}
	}
	req := strings.TrimSpace(requested)
	if req != "" {
		for i := range group {
			if group[i].ID == req {
				cp := group[i]
				return &cp, nil
			}
		}
		names := make([]string, len(group))
		for i, g := range group {
			names[i] = g.ID
		}
		known := "（空）"
		if len(names) > 0 {
			known = strings.Join(names, "、")
		}
		return nil, &MediaError{
			Code:    CodeNoMediaModel,
			Message: fmt.Sprintf("目录里没有%s模型「%s」。可用：%s", tagLabel(tag), req, known),
		}
	}
	if len(group) == 0 {
		return nil, &MediaError{
			Code:    CodeNoMediaModel,
			Message: fmt.Sprintf("该区账号的产品配置里没有任何带 %s 标签的模型（%s）。", tag, tagLabel(tag)),
		}
	}
	cp := group[0]
	return &cp, nil
}

func tagLabel(tag string) string {
	switch tag {
	case TagTextToImage:
		return "文生图"
	case TagImageToImage:
		return "图生图"
	case TagTextToVideo:
		return "文生视频"
	case TagImageToVideo:
		return "图生视频"
	default:
		return tag
	}
}

// -----------------------------------------------------------------------------
// Image & video request body builders & validators
// -----------------------------------------------------------------------------

// ParseSize parses "WxH" (defaulting empty / "auto" to 1024x1024).
func ParseSize(size string) (int, int, error) {
	text := strings.TrimSpace(size)
	if text == "" || strings.EqualFold(text, "auto") {
		text = DefaultImageSize
	}
	m := sizePattern.FindStringSubmatch(text)
	if len(m) != 3 {
		return 0, 0, &MediaError{
			Code:    CodeInvalidArgs,
			Message: fmt.Sprintf("size 要写成「宽x高」，如 1024x1024、1536x1024、1024x1536（给定 %q）", size),
		}
	}
	w, _ := strconv.Atoi(m[1])
	h, _ := strconv.Atoi(m[2])
	if w < 16 || h < 16 {
		return 0, 0, &MediaError{
			Code:    CodeInvalidArgs,
			Message: fmt.Sprintf("size 的宽高都得大于 16 像素（给定 %s）", text),
		}
	}
	return w, h, nil
}

// CheckSize validates total pixel count against ImageMaxPixels (4 MP) and returns "WxH".
func CheckSize(size string) (string, error) {
	w, h, err := ParseSize(size)
	if err != nil {
		return "", err
	}
	pixels := w * h
	if pixels > ImageMaxPixels {
		return "", &MediaError{
			Code: CodeInvalidArgs,
			Message: fmt.Sprintf("size %dx%d = %.2f MP 超过上限 %.2f MP。",
				w, h, float64(pixels)/1_000_000.0, float64(ImageMaxPixels)/1_000_000.0),
		}
	}
	return fmt.Sprintf("%dx%d", w, h), nil
}

// BuildImageBody builds the upstream /v2/images/generations JSON body matching
// wb_media.build_image_body.
func BuildImageBody(modelID, prompt, size string, count int) (map[string]any, error) {
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return nil, &MediaError{Code: CodeInvalidArgs, Message: "prompt 必填，且必须是非空字符串"}
	}
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return nil, &MediaError{Code: CodeInvalidArgs, Message: "model 必填"}
	}
	if count != 1 {
		return nil, &MediaError{Code: CodeInvalidArgs, Message: "本网关一次生成一张图（n 只能为 1）。"}
	}
	normSize, err := CheckSize(size)
	if err != nil {
		return nil, err
	}
	body := map[string]any{
		"model":  modelID,
		"prompt": prompt,
		"size":   normSize,
	}
	if strings.HasPrefix(modelID, "hunyuan-") {
		body["n"] = 1
		return body, nil
	}
	if strings.HasPrefix(modelID, "gemini-") {
		return body, nil
	}
	body["response_format"] = "b64_json"
	return body, nil
}

// BuildEditBody builds the upstream /v2/images/edits JSON body matching wb_media.build_edit_body.
func BuildEditBody(modelID, prompt, size string, images []string) (map[string]any, error) {
	if len(images) == 0 {
		return nil, &MediaError{Code: CodeInvalidArgs, Message: "改图要带 image（data URL）。"}
	}
	for _, img := range images {
		if !strings.HasPrefix(img, "data:image/") {
			return nil, &MediaError{Code: CodeInvalidArgs, Message: "改图的 image 必须已经归一成 data:image/*;base64,... 形式"}
		}
	}
	body, err := BuildImageBody(modelID, prompt, size, 1)
	if err != nil {
		return nil, err
	}
	body["image"] = images
	return body, nil
}

// ClassifyImageInput classifies an input image string as "data_url" or "url",
// rejecting local file paths and file:// URLs (SSRF / arbitrary file read protection).
func ClassifyImageInput(value string) (kind string, normalized string, err error) {
	text := strings.TrimSpace(value)
	if text == "" {
		return "", "", &MediaError{Code: CodeInvalidArgs, Message: "image 是空字符串"}
	}
	lower := strings.ToLower(text)
	if strings.HasPrefix(lower, "data:") {
		m := dataURLPattern.FindStringSubmatch(text)
		if len(m) != 3 {
			return "", "", &MediaError{Code: CodeInvalidArgs, Message: "image 看起来是 data URL，但格式不对（需要 data:image/*;base64,...）"}
		}
		mimeType := strings.ToLower(strings.TrimSpace(m[1]))
		if !strings.HasPrefix(mimeType, "image/") {
			return "", "", &MediaError{Code: CodeInvalidArgs, Message: fmt.Sprintf("data URL 的媒体类型必须是 image/*，给定 %s", mimeType)}
		}
		if strings.TrimSpace(m[2]) == "" {
			return "", "", &MediaError{Code: CodeInvalidArgs, Message: "data URL 里的 base64 是空的"}
		}
		return "data_url", text, nil
	}
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		return "url", text, nil
	}
	if strings.HasPrefix(lower, "file://") {
		return "", "", &MediaError{Code: CodeInvalidArgs, Message: "本网关不接受 file:// 输入（会把服务器本地文件发给上游）。请把图片读成 data:image/*;base64,... 再传。"}
	}
	return "", "", &MediaError{Code: CodeInvalidArgs, Message: "image 只接受 data:image/*;base64,... 或公网 http(s) URL。本地路径与 file:// 一律拒绝。"}
}

// DecodedBase64Length estimates the decoded byte length of a data URL's base64 payload.
func DecodedBase64Length(text string) int {
	m := dataURLPattern.FindStringSubmatch(text)
	if len(m) != 3 {
		return 0
	}
	body := strings.TrimSpace(m[2])
	padding := strings.Count(body, "=")
	n := len(body)*3/4 - padding
	if n < 0 {
		return 0
	}
	return n
}

// SniffImageMIME detects image MIME type from magic bytes, falling back to fallback.
func SniffImageMIME(data []byte, fallback string) string {
	if fallback == "" {
		fallback = "image/png"
	}
	if len(data) >= 4 && data[0] == 0x89 && data[1] == 0x50 && data[2] == 0x4E && data[3] == 0x47 {
		return "image/png"
	}
	if len(data) >= 3 && data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF {
		return "image/jpeg"
	}
	if len(data) >= 4 && string(data[:4]) == "GIF8" {
		return "image/gif"
	}
	if len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
		return "image/webp"
	}
	if len(data) >= 2 && data[0] == 'B' && data[1] == 'M' {
		return "image/bmp"
	}
	return fallback
}

// IsPublicIP reports whether ip is a globally routable public IP address.
func IsPublicIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	if ip4 := ip.To4(); ip4 != nil {
		// Reject CGNAT 100.64.0.0/10, benchmark 198.18.0.0/15, and reserved 240.0.0.0/4.
		if ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127 {
			return false
		}
		if ip4[0] == 198 && (ip4[1] == 18 || ip4[1] == 19) {
			return false
		}
		if ip4[0] >= 240 {
			return false
		}
	}
	return true
}

// AssertPublicURL verifies that rawURL is http(s) and resolves exclusively to public IPs.
func AssertPublicURL(ctx context.Context, rawURL, label string) error {
	if label == "" {
		label = "输入图"
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return &MediaError{Code: CodeInvalidArgs, Message: fmt.Sprintf("%s URL 格式无效：%v", label, err)}
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return &MediaError{Code: CodeInvalidArgs, Message: fmt.Sprintf("%s URL 只支持 http/https（给定 %s）", label, u.Scheme)}
	}
	host := u.Hostname()
	if host == "" {
		return &MediaError{Code: CodeInvalidArgs, Message: fmt.Sprintf("%s URL 没有主机名：%s", label, rawURL)}
	}
	if ip := net.ParseIP(host); ip != nil {
		if !IsPublicIP(ip) {
			return &MediaError{Code: CodeInvalidArgs, Message: fmt.Sprintf("%s URL 指向非公网地址 %s，已拒绝（防 SSRF）：%s", label, ip.String(), rawURL)}
		}
		return nil
	}
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip", host)
	if err != nil || len(ips) == 0 {
		return &MediaError{Code: CodeInvalidArgs, Message: fmt.Sprintf("%s URL 解析失败（%s）：%v", label, host, err)}
	}
	for _, ip := range ips {
		if !IsPublicIP(ip) {
			return &MediaError{Code: CodeInvalidArgs, Message: fmt.Sprintf("%s URL 指向非公网地址 %s，已拒绝（防 SSRF）：%s", label, ip.String(), rawURL)}
		}
	}
	return nil
}

// ResolveInputImage normalizes a data URL or public http(s) URL into a data:image/*;base64,... string.
func ResolveInputImage(ctx context.Context, value string, checkPublic bool) (string, error) {
	kind, text, err := ClassifyImageInput(value)
	if err != nil {
		return "", err
	}
	if kind == "data_url" {
		n := DecodedBase64Length(text)
		if n <= 0 {
			return "", &MediaError{Code: CodeInvalidArgs, Message: "输入图（内联 data URL）是空文件"}
		}
		if n > MaxInputImageBytes {
			return "", &MediaError{Code: CodeInvalidArgs, Message: fmt.Sprintf("输入图 %.1f MB，超过 %.0f MB 上限", float64(n)/1048576.0, float64(MaxInputImageBytes)/1048576.0)}
		}
		return text, nil
	}

	if checkPublic {
		if err := AssertPublicURL(ctx, text, "输入图"); err != nil {
			return "", err
		}
	}

	client := &http.Client{
		Timeout: InputImageTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, text, nil)
	if err != nil {
		return "", &MediaError{Code: CodeInvalidArgs, Message: fmt.Sprintf("输入图 URL 无效：%v", err)}
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", &MediaError{Code: CodeInvalidArgs, Message: fmt.Sprintf("下载输入图失败：%v", err)}
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return "", &MediaError{Code: CodeInvalidArgs, Message: fmt.Sprintf("输入图 URL 返回重定向（HTTP %d），已拒绝跟随：%s", resp.StatusCode, text)}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", &MediaError{Code: CodeInvalidArgs, Message: fmt.Sprintf("下载输入图失败（HTTP %d）：%s", resp.StatusCode, text)}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxInputImageBytes+1))
	if err != nil {
		return "", &MediaError{Code: CodeInvalidArgs, Message: fmt.Sprintf("读取输入图失败：%v", err)}
	}
	if len(data) == 0 {
		return "", &MediaError{Code: CodeInvalidArgs, Message: fmt.Sprintf("输入图（%s）是空文件", text)}
	}
	if len(data) > MaxInputImageBytes {
		return "", &MediaError{Code: CodeInvalidArgs, Message: fmt.Sprintf("输入图 %.1f MB，超过 %.0f MB 上限", float64(len(data))/1048576.0, float64(MaxInputImageBytes)/1048576.0)}
	}

	ct := strings.ToLower(strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0]))
	mimeType := ""
	if strings.HasPrefix(ct, "image/") {
		mimeType = ct
	} else {
		if u, uErr := url.Parse(text); uErr == nil {
			ext := strings.ToLower(filepath.Ext(u.Path))
			mimeType = mimeByExtension[ext]
		}
		if mimeType == "" {
			mimeType = SniffImageMIME(data, "image/png")
		}
	}
	return fmt.Sprintf("data:%s;base64,%s", mimeType, base64.StdEncoding.EncodeToString(data)), nil
}

// VideoParams holds validated parameters for a video generation request.
type VideoParams struct {
	Seconds      int
	Resolution   string
	AspectRatio  string
	EnableAudio  bool
	ImageToVideo bool
	Warnings     []string
}

// ResolveVideoParams validates and normalizes a video generation request against
// optional model VideoGenerationConfig and gateway maxDuration cap.
func ResolveVideoParams(req map[string]any, gen *VideoGenerationConfig, maxDuration int) (VideoParams, error) {
	prompt, _ := req["prompt"].(string)
	if strings.TrimSpace(prompt) == "" {
		return VideoParams{}, &MediaError{Code: CodeInvalidArgs, Message: "prompt 必填，且必须是非空字符串"}
	}
	promptLimit := DefaultPromptLimit
	if gen != nil && gen.MaxPromptLength != nil && *gen.MaxPromptLength > 0 {
		promptLimit = *gen.MaxPromptLength
	}
	if len([]rune(prompt)) > promptLimit {
		return VideoParams{}, &MediaError{Code: CodeInvalidArgs, Message: fmt.Sprintf("prompt 不能超过 %d 字符", promptLimit)}
	}
	if neg, ok := req["negative_prompt"].(string); ok && len([]rune(neg)) > promptLimit {
		return VideoParams{}, &MediaError{Code: CodeInvalidArgs, Message: fmt.Sprintf("negative_prompt 不能超过 %d 字符", promptLimit)}
	}

	var warnings []string
	hasImage := asNonEmptyString(req["image"]) != "" || asNonEmptyString(req["input_reference"]) != ""
	if refs := extractReferenceList(req, "reference_images"); len(refs) > 0 {
		hasImage = true
	}

	// Seconds / duration
	rawSec, hasSec := req["seconds"]
	if !hasSec || rawSec == nil {
		rawSec, hasSec = req["duration"]
	}
	seconds := 0
	if hasSec && rawSec != nil {
		coerced, ok := coerceIntSeconds(rawSec)
		if !ok {
			return VideoParams{}, &MediaError{Code: CodeInvalidArgs, Message: fmt.Sprintf("seconds 要写成整数秒数（给定 %v）", rawSec)}
		}
		seconds = coerced
	}
	if seconds <= 0 {
		if gen != nil && gen.DefaultSeconds != nil && *gen.DefaultSeconds > 0 {
			seconds = *gen.DefaultSeconds
		} else {
			seconds = DefaultVideoSeconds
		}
	}
	if gen != nil && gen.MinSeconds != nil && gen.MaxSeconds != nil {
		if seconds < *gen.MinSeconds || seconds > *gen.MaxSeconds {
			return VideoParams{}, &MediaError{
				Code:    CodeInvalidArgs,
				Message: fmt.Sprintf("时长必须在 %d 到 %d 秒之间（给定 %d）", *gen.MinSeconds, *gen.MaxSeconds, seconds),
			}
		}
	}
	if maxDuration > 0 && seconds > maxDuration {
		return VideoParams{}, &MediaError{
			Code:    CodeInvalidArgs,
			Message: fmt.Sprintf("本网关的媒体设置把视频时长限制在 %d 秒以内（给定 %d 秒）", maxDuration, seconds),
		}
	}

	// Resolution
	var resolutions []string
	defaultRes := ""
	if gen != nil {
		resolutions = gen.Resolutions
		defaultRes = gen.DefaultResolution
	}
	resolution := defaultRes
	askedRes := asNonEmptyString(req["resolution"])
	askedSize := asNonEmptyString(req["size"])
	if askedRes != "" {
		if len(resolutions) > 0 {
			hit := matchCaseInsensitive(resolutions, askedRes)
			if hit == "" {
				warnings = append(warnings, fmt.Sprintf("resolution %s 不被该模型支持（可选 %s）；改用 %s", askedRes, strings.Join(resolutions, "、"), nonEmptyOr(defaultRes, "上游默认")))
				resolution = defaultRes
			} else {
				resolution = hit
			}
		} else {
			resolution = askedRes
		}
	} else if askedSize != "" {
		res, warn, err := sizeToResolution(askedSize, resolutions, defaultRes)
		if err != nil {
			return VideoParams{}, err
		}
		resolution = res
		if warn != "" {
			warnings = append(warnings, warn)
		}
	}

	// Aspect ratio (text-to-video only)
	aspectRatio := ""
	if !hasImage {
		allowed := videoAspectRatios
		if gen != nil && len(gen.AspectRatios) > 0 {
			allowed = gen.AspectRatios
		}
		defaultAR := DefaultVideoAspectRatio
		if gen != nil && gen.DefaultAspectRatio != "" {
			defaultAR = gen.DefaultAspectRatio
		}
		askedAR := asNonEmptyString(req["aspect_ratio"])
		if askedAR == "" {
			if askedSize != "" {
				w, h, err := ParseSize(askedSize)
				if err != nil {
					return VideoParams{}, err
				}
				switch {
				case w > h:
					askedAR = "16:9"
				case w < h:
					askedAR = "9:16"
				default:
					askedAR = "1:1"
				}
			} else {
				askedAR = defaultAR
			}
		}
		hit := matchCaseInsensitive(allowed, askedAR)
		if hit == "" {
			warnings = append(warnings, fmt.Sprintf("aspect_ratio %s 不在该模型的可选集合（%s）；改用 %s", askedAR, strings.Join(allowed, "、"), defaultAR))
			hit = defaultAR
		}
		aspectRatio = hit
	}

	// Audio
	enableAudio := true
	if gen != nil && gen.DefaultEnableAudio != nil {
		enableAudio = *gen.DefaultEnableAudio
	}
	if b, ok := req["enable_audio"].(bool); ok {
		enableAudio = b
	}
	if !enableAudio && gen != nil && gen.AudioMode == "always-on" {
		warnings = append(warnings, "该模型音频常开（audioMode=always-on），enable_audio=false 可能被忽略")
		enableAudio = true
	}

	return VideoParams{
		Seconds:      seconds,
		Resolution:   resolution,
		AspectRatio:  aspectRatio,
		EnableAudio:  enableAudio,
		ImageToVideo: hasImage,
		Warnings:     warnings,
	}, nil
}

// BuildVideoBody builds the upstream /v2/videos/generations payload matching wb_media.build_video_body.
func BuildVideoBody(modelID string, req map[string]any, params VideoParams) (map[string]any, error) {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return nil, &MediaError{Code: CodeInvalidArgs, Message: "model 必填"}
	}
	prompt, _ := req["prompt"].(string)
	negPrompt, _ := req["negative_prompt"].(string)

	body := map[string]any{
		"prompt":          prompt,
		"model":           modelID,
		"seconds":         params.Seconds,
		"negative_prompt": negPrompt,
		"watermark":       false,
	}
	if img := firstNonEmpty(asNonEmptyString(req["image"]), asNonEmptyString(req["input_reference"])); img != "" {
		body["image_url"] = img
	}
	if lastImg := asNonEmptyString(req["last_image"]); lastImg != "" {
		body["last_image_url"] = lastImg
	}
	if refs := extractReferenceList(req, "reference_images"); len(refs) > 0 {
		items := make([]map[string]string, 0, len(refs))
		for _, u := range refs {
			items = append(items, map[string]string{"image_url": u})
		}
		body["reference_images"] = items
	}
	if refs := extractReferenceList(req, "reference_videos"); len(refs) > 0 {
		items := make([]map[string]string, 0, len(refs))
		for _, u := range refs {
			items = append(items, map[string]string{"video_url": u})
		}
		body["reference_videos"] = items
	}
	if refs := extractReferenceList(req, "reference_audios"); len(refs) > 0 {
		items := make([]map[string]string, 0, len(refs))
		for _, u := range refs {
			items = append(items, map[string]string{"audio_url": u})
		}
		body["reference_audios"] = items
	}

	extra := map[string]any{
		"enable_audio": params.EnableAudio,
	}
	if params.Resolution != "" {
		extra["resolution"] = params.Resolution
	}
	if !params.ImageToVideo && params.AspectRatio != "" {
		extra["aspect_ratio"] = params.AspectRatio
	}
	body["extra_parameters"] = extra
	return body, nil
}

// -----------------------------------------------------------------------------
// Upstream response envelope parsers & failure classification
// -----------------------------------------------------------------------------

// ImageOutcome holds parsed fields from upstream /v2/images/*.
type ImageOutcome struct {
	URL           string
	B64           string
	Credit        *float64
	Created       int64
	RevisedPrompt string
}

func unwrapEnvelope(payload map[string]any, what string) (map[string]any, error) {
	if payload == nil {
		return nil, &MediaError{Code: CodeUpstream, Message: fmt.Sprintf("上游返回的不是 JSON 对象（%s）", what)}
	}
	if rawCode, ok := payload["code"]; ok && rawCode != nil {
		if code, okNum := toIntVal(rawCode); okNum && code != 0 {
			msg := asNonEmptyString(payload["msg"])
			if msg == "" {
				msg = "unknown error"
			}
			reqID := asNonEmptyString(payload["request_id"])
			suffix := ""
			if reqID != "" {
				suffix = fmt.Sprintf("（request_id %s）", reqID)
			}
			return nil, &MediaError{
				Code:    CodeUpstream,
				Message: fmt.Sprintf("%s失败（code %d）: %s%s", what, code, msg, suffix),
			}
		}
	}
	if data, ok := payload["data"].(map[string]any); ok {
		return data, nil
	}
	return map[string]any{}, nil
}

// ParseImageResponse parses an upstream /v2/images/generations or /edits JSON envelope.
func ParseImageResponse(payload map[string]any) (*ImageOutcome, error) {
	data, err := unwrapEnvelope(payload, "生图")
	if err != nil {
		return nil, err
	}
	var first map[string]any
	if items, ok := data["data"].([]any); ok && len(items) > 0 {
		first, _ = items[0].(map[string]any)
	}
	urlVal := asNonEmptyString(first["url"])
	b64Val := asNonEmptyString(first["b64_json"])
	if urlVal == "" && b64Val == "" {
		return nil, &MediaError{Code: CodeEmptyResult, Message: "上游返回成功，但 data.data 里既没有 url 也没有 b64_json"}
	}
	out := &ImageOutcome{
		URL:           urlVal,
		B64:           b64Val,
		RevisedPrompt: asNonEmptyString(first["revised_prompt"]),
	}
	if usageObj, ok := data["usage"].(map[string]any); ok {
		if c, ok := toFloatVal(usageObj["credit"]); ok {
			out.Credit = &c
		}
	}
	if created, ok := toIntVal(data["created"]); ok && created > 0 {
		out.Created = int64(created)
	}
	return out, nil
}

// ParseVideoSubmission parses an upstream /v2/videos/generations response and returns the task ID.
func ParseVideoSubmission(payload map[string]any) (string, error) {
	data, err := unwrapEnvelope(payload, "提交生视频任务")
	if err != nil {
		return "", err
	}
	taskID := asNonEmptyString(data["id"])
	if taskID == "" {
		return "", &MediaError{Code: CodeEmptyResult, Message: "上游没返回 task id，无法进入轮询"}
	}
	return taskID, nil
}

// ParseVideoTask parses an upstream /v2/videos/tasks polling response.
func ParseVideoTask(payload map[string]any) (*VideoPollResult, error) {
	data, err := unwrapEnvelope(payload, "轮询生视频任务")
	if err != nil {
		return nil, err
	}
	status := strings.ToLower(asNonEmptyString(data["status"]))
	if status == "" {
		status = "unknown"
	}
	var videos []string
	if status == "completed" {
		if items, ok := data["data"].([]any); ok {
			for _, it := range items {
				if obj, ok := it.(map[string]any); ok {
					if u := asNonEmptyString(obj["url"]); u != "" {
						videos = append(videos, u)
					}
				}
			}
		}
	}
	res := &VideoPollResult{
		Status: status,
		Videos: videos,
	}
	if usageObj, ok := data["usage"].(map[string]any); ok {
		if c, ok := toFloatVal(usageObj["credit"]); ok {
			res.Credit = &c
		}
	}
	errMsg, errCode := parseTaskError(data)
	res.Error = errMsg
	res.ErrorCode = errCode
	return res, nil
}

func parseTaskError(data map[string]any) (string, string) {
	raw := data["error"]
	if m, ok := raw.(map[string]any); ok {
		msg := firstNonEmpty(
			asNonEmptyString(m["message"]),
			asNonEmptyString(m["msg"]),
			asNonEmptyString(m["error_message"]),
			asNonEmptyString(m["detail"]),
		)
		code := firstNonEmpty(
			asNonEmptyString(m["code"]),
			asNonEmptyString(m["error_code"]),
			asNonEmptyString(m["type"]),
		)
		if msg == "" && code != "" {
			msg = fmt.Sprintf("上游错误码 %s（未给说明）", code)
		}
		if msg == "" {
			if encoded, err := json.Marshal(m); err == nil {
				s := string(encoded)
				if len(s) > 400 {
					s = s[:400]
				}
				msg = s
			}
		}
		return msg, code
	}
	msg := firstNonEmpty(asNonEmptyString(raw), asNonEmptyString(data["error_message"]))
	return msg, ""
}

// DescribeMediaFailure translates a non-2xx HTTP response into a classified MediaError.
func DescribeMediaFailure(status int, bodyText, phase string) *MediaError {
	detail := strings.TrimSpace(bodyText)
	message := detail
	if strings.HasPrefix(detail, "{") {
		var parsed map[string]any
		if json.Unmarshal([]byte(detail), &parsed) == nil && parsed != nil {
			if msg := asNonEmptyString(parsed["msg"]); msg != "" {
				if code, ok := parsed["code"]; ok && code != nil {
					message = fmt.Sprintf("code %v: %s", code, msg)
				} else {
					message = msg
				}
			}
		}
	}
	if len(detail) > 2000 {
		detail = detail[:2000]
	}
	if len(message) > 400 {
		message = message[:400]
	}

	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return &MediaError{Code: CodeAuth, Message: fmt.Sprintf("凭据被上游拒绝（HTTP %d）：%s", status, message), Status: status, Detail: detail}
	case status == http.StatusPaymentRequired:
		return &MediaError{Code: CodeNoCredit, Message: fmt.Sprintf("积分不足（HTTP 402）：%s", message), Status: status, Detail: detail}
	case status == http.StatusTooManyRequests:
		return &MediaError{Code: CodeRateLimit, Message: fmt.Sprintf("触发上游限流（HTTP 429）：%s", message), Status: status, Detail: detail}
	case status == http.StatusNotFound:
		return &MediaError{Code: CodeNoRoute, Message: fmt.Sprintf("该区没有这条媒体路由（HTTP 404）：%s", message), Status: status, Detail: detail}
	case phase == "submit" && status >= 400 && status < 500:
		return &MediaError{Code: CodeRejected, Message: fmt.Sprintf("上游拒绝了参数（未扣积分）：%s", message), Status: status, Detail: detail}
	default:
		return &MediaError{Code: CodeUpstream, Message: fmt.Sprintf("上游失败（HTTP %d）：%s", status, message), Status: status, Detail: detail}
	}
}

// ParseSupportedSecondsRange parses an upstream duration-range hint from an error message.
func ParseSupportedSecondsRange(text string) (int, int, bool) {
	m := secondsRangeRe.FindStringSubmatch(text)
	if len(m) != 3 {
		return 0, 0, false
	}
	lo, err1 := strconv.ParseFloat(m[1], 64)
	hi, err2 := strconv.ParseFloat(m[2], 64)
	if err1 != nil || err2 != nil || lo <= 0 || hi < lo {
		return 0, 0, false
	}
	return int(lo), int(hi), true
}

// -----------------------------------------------------------------------------
// Per-key minute rate limiter & daily credit tracker
// -----------------------------------------------------------------------------

type rateBucketKey struct {
	keyID  string
	minute int64
}

// RateLimiter enforces per-API-key per-minute image generation rate limits.
type RateLimiter struct {
	mu      sync.Mutex
	buckets map[rateBucketKey]int
	nowFunc func() time.Time
}

// NewRateLimiter creates an in-memory minute-bucket rate limiter.
func NewRateLimiter(nowFunc func() time.Time) *RateLimiter {
	if nowFunc == nil {
		nowFunc = time.Now
	}
	return &RateLimiter{
		buckets: make(map[rateBucketKey]int),
		nowFunc: nowFunc,
	}
}

// Allow checks and consumes one request slot for keyID under perMinute.
// Returns (true, 0) when allowed, or (false, waitSeconds) when rate-limited.
func (rl *RateLimiter) Allow(keyID string, perMinute int) (bool, int) {
	if perMinute <= 0 {
		return true, 0
	}
	now := rl.nowFunc()
	epoch := now.Unix()
	bucket := epoch / 60

	rl.mu.Lock()
	defer rl.mu.Unlock()

	for k := range rl.buckets {
		if k.minute != bucket {
			delete(rl.buckets, k)
		}
	}
	slot := rateBucketKey{keyID: keyID, minute: bucket}
	used := rl.buckets[slot]
	if used >= perMinute {
		wait := int(60 - (epoch % 60))
		if wait < 1 {
			wait = 1
		}
		return false, wait
	}
	rl.buckets[slot] = used + 1
	return true, 0
}

type daySpendKey struct {
	keyID string
	day   string
}

// CreditTracker tracks per-API-key daily media credit expenditure in memory.
type CreditTracker struct {
	mu      sync.Mutex
	spend   map[daySpendKey]float64
	nowFunc func() time.Time
}

// NewCreditTracker creates a daily per-key media credit tracker.
func NewCreditTracker(nowFunc func() time.Time) *CreditTracker {
	if nowFunc == nil {
		nowFunc = time.Now
	}
	return &CreditTracker{
		spend:   make(map[daySpendKey]float64),
		nowFunc: nowFunc,
	}
}

func (ct *CreditTracker) today() string {
	return ct.nowFunc().Format("2006-01-02")
}

// Spent returns credits already spent today by keyID.
func (ct *CreditTracker) Spent(keyID string) float64 {
	ct.mu.Lock()
	defer ct.mu.Unlock()
	return ct.spend[daySpendKey{keyID: keyID, day: ct.today()}]
}

// Add records actual spent credits for keyID and prunes previous days.
func (ct *CreditTracker) Add(keyID string, credit float64) {
	if credit <= 0 || math.IsNaN(credit) || math.IsInf(credit, 0) {
		return
	}
	today := ct.today()
	ct.mu.Lock()
	defer ct.mu.Unlock()
	for k := range ct.spend {
		if k.day != today {
			delete(ct.spend, k)
		}
	}
	slot := daySpendKey{keyID: keyID, day: today}
	ct.spend[slot] += credit
}

// Allow checks whether spending cost would keep keyID within dailyLimit (0 = unlimited).
func (ct *CreditTracker) Allow(keyID string, cost float64, dailyLimit int) (bool, string) {
	if dailyLimit <= 0 {
		return true, ""
	}
	spent := ct.Spent(keyID)
	if cost < 0 {
		cost = 0
	}
	if spent+cost > float64(dailyLimit) {
		return false, fmt.Sprintf("本 Key 今日媒体花费已达 %.2f / %d 积分上限（本次预估 %g）", spent, dailyLimit, cost)
	}
	return true, ""
}

// -----------------------------------------------------------------------------
// Caller auth context & Media Service HTTP handlers
// -----------------------------------------------------------------------------

// CallerInfo carries authenticated caller metadata injected by the gateway router.
type CallerInfo struct {
	KeyID           string
	KeyRealm        string
	AllowedAccounts map[string]bool
	IsPanel         bool
}

type callerCtxKey struct{}

// WithCaller attaches CallerInfo to a request context.
func WithCaller(ctx context.Context, info CallerInfo) context.Context {
	return context.WithValue(ctx, callerCtxKey{}, info)
}

// CallerFromContext extracts CallerInfo from ctx (returns zero CallerInfo if absent).
func CallerFromContext(ctx context.Context) CallerInfo {
	if info, ok := ctx.Value(callerCtxKey{}).(CallerInfo); ok {
		return info
	}
	return CallerInfo{}
}

// RuntimeMeta supplies non-media gateway settings needed to construct outbound headers.
type RuntimeMeta struct {
	PrivateData        string
	DeviceToken        string
	Versions           map[string]string
	RestrictionHoldSec int
}

// ServiceOptions configures a media Service.
type ServiceOptions struct {
	AccountsDir          string
	OutDir               string
	Pool                 *account.Pool
	Clients              *upstream.ClientPool
	UsageWriter          *usage.Writer
	MediaSlots           int
	ConfigFunc           func() MediaConfig
	RuntimeMetaFunc      func() RuntimeMeta
	UpstreamBaseFunc     func(realm, product string) (string, string)
	CheckPublicInputURLs *bool // default true; tests may set false to allow httptest localhost URLs
	PollInterval         time.Duration
	PollTimeout          time.Duration
	NowFunc              func() time.Time
}

// Service implements all /v1/images/*, /v1/videos/*, and /v1/media/* endpoints
// with anti-risk header parity, isolated ClientPool transport, rate limiting,
// daily credit caps, concurrency semaphores, and async video task polling.
type Service struct {
	accountsDir          string
	pool                 *account.Pool
	clients              *upstream.ClientPool
	usageWriter          *usage.Writer
	configFunc           func() MediaConfig
	runtimeMetaFunc      func() RuntimeMeta
	upstreamBaseFunc     func(realm, product string) (string, string)
	checkPublicInputURLs bool
	nowFunc              func() time.Time

	mediaSlots    chan struct{}
	maxMediaSlots int
	inflight      atomic.Int64

	rateLimiter   *RateLimiter
	creditTracker *CreditTracker
	tasks         *TaskStore

	catalogMu      sync.RWMutex
	catalogRaw     map[string]map[string]any
	learnedRangeMu sync.RWMutex
	learnedRanges  map[string][2]int
}

// NewService creates a ready-to-use media Service.
func NewService(opts ServiceOptions) *Service {
	slots := opts.MediaSlots
	if slots <= 0 {
		slots = DefaultMediaSlots
	}
	nowFn := opts.NowFunc
	if nowFn == nil {
		nowFn = time.Now
	}
	cfgFn := opts.ConfigFunc
	if cfgFn == nil {
		dir := opts.AccountsDir
		cfgFn = func() MediaConfig {
			return LoadMediaConfig(dir)
		}
	}
	metaFn := opts.RuntimeMetaFunc
	if metaFn == nil {
		metaFn = func() RuntimeMeta {
			return RuntimeMeta{PrivateData: "auto"}
		}
	}
	baseFn := opts.UpstreamBaseFunc
	if baseFn == nil {
		baseFn = identity.EndpointFor
	}
	clients := opts.Clients
	if clients == nil {
		clients = upstream.NewClientPool()
	}
	checkPublic := true
	if opts.CheckPublicInputURLs != nil {
		checkPublic = *opts.CheckPublicInputURLs
	}
	outDir := opts.OutDir
	if outDir == "" {
		if opts.AccountsDir != "" {
			outDir = filepath.Join(opts.AccountsDir, "media")
		} else {
			outDir = filepath.Join(".", "media")
		}
	}

	s := &Service{
		accountsDir:          opts.AccountsDir,
		pool:                 opts.Pool,
		clients:              clients,
		usageWriter:          opts.UsageWriter,
		configFunc:           cfgFn,
		runtimeMetaFunc:      metaFn,
		upstreamBaseFunc:     baseFn,
		checkPublicInputURLs: checkPublic,
		nowFunc:              nowFn,
		mediaSlots:           make(chan struct{}, slots),
		maxMediaSlots:        slots,
		rateLimiter:          NewRateLimiter(nowFn),
		creditTracker:        NewCreditTracker(nowFn),
		catalogRaw:           make(map[string]map[string]any),
		learnedRanges:        make(map[string][2]int),
	}

	initialCfg := cfgFn()
	videoConc := initialCfg.VideoConcurrency
	if videoConc <= 0 {
		videoConc = DefaultVideoConcurrency
	}

	s.tasks = NewTaskStore(TaskStoreOptions{
		OutDir:       outDir,
		Concurrency:  videoConc,
		PollInterval: opts.PollInterval,
		PollTimeout:  opts.PollTimeout,
		NowFunc:      nowFn,
		PollFunc:     s.pollUpstreamVideoTask,
		DownloadFunc: s.downloadUpstreamVideo,
		SubmitFunc:   s.submitWaitingVideoTask,
		OnFinish:     s.onVideoTaskFinish,
	})
	return s
}

// Close shuts down background video polling goroutines.
func (s *Service) Close() {
	if s.tasks != nil {
		s.tasks.Close()
	}
}

// Tasks exposes the underlying TaskStore for inspection or testing.
func (s *Service) Tasks() *TaskStore {
	return s.tasks
}

// SetCatalogCache seeds or replaces the cached /v3/config raw payload for realm.
func (s *Service) SetCatalogCache(realm string, payload map[string]any) {
	s.catalogMu.Lock()
	s.catalogRaw[realm] = payload
	s.catalogMu.Unlock()
}

// ServeHTTP dispatches all supported media endpoints.
func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch {
	case r.Method == http.MethodPost && (path == "/v1/images/generations" || path == "/images/generations"):
		s.HandleImageGenerations(w, r)
	case r.Method == http.MethodPost && (path == "/v1/images/edits" || path == "/images/edits"):
		s.HandleImageEdits(w, r)
	case r.Method == http.MethodPost && (path == "/v1/videos/generations" || path == "/videos/generations" || path == "/v1/videos" || path == "/videos"):
		s.HandleVideoGenerations(w, r)
	case r.Method == http.MethodGet && (path == "/v1/media/models" || path == "/media/models"):
		s.HandleMediaModels(w, r)
	case strings.HasPrefix(path, "/v1/media/tasks") || strings.HasPrefix(path, "/v1/videos/"):
		s.HandleMediaTasks(w, r)
	default:
		writeError(w, http.StatusNotFound, "not found", "invalid_request_error")
	}
}

// HandleImageGenerations handles POST /v1/images/generations.
func (s *Service) HandleImageGenerations(w http.ResponseWriter, r *http.Request) {
	cfg := s.currentConfig()
	if !cfg.Enabled {
		writeError(w, http.StatusNotFound, "not found", "invalid_request_error")
		return
	}
	payload, err := readJSONBody(r, MediaMaxPayloadBytes)
	if err != nil {
		s.writeMediaError(w, err)
		return
	}
	s.executeImageRequest(w, r, cfg, "generate", payload)
}

// HandleImageEdits handles POST /v1/images/edits (supports both application/json
// and multipart/form-data).
func (s *Service) HandleImageEdits(w http.ResponseWriter, r *http.Request) {
	cfg := s.currentConfig()
	if !cfg.Enabled {
		writeError(w, http.StatusNotFound, "not found", "invalid_request_error")
		return
	}
	payload, err := parseImageEditRequest(r, MediaMaxPayloadBytes)
	if err != nil {
		s.writeMediaError(w, err)
		return
	}
	s.executeImageRequest(w, r, cfg, "edit", payload)
}

func (s *Service) executeImageRequest(w http.ResponseWriter, r *http.Request, cfg MediaConfig, kind string, payload map[string]any) {
	caller := CallerFromContext(r.Context())
	realm, err := resolveRealm(caller, cfg)
	if err != nil {
		s.writeMediaError(w, err)
		return
	}

	prompt, _ := payload["prompt"].(string)
	if strings.TrimSpace(prompt) == "" {
		s.writeMediaError(w, &MediaError{Code: CodeInvalidArgs, Message: "prompt 必填，且必须是非空字符串"})
		return
	}

	models, err := s.mediaCatalog(r.Context(), realm, cfg)
	if err != nil {
		s.writeMediaError(w, err)
		return
	}
	tag := TagTextToImage
	if kind == "edit" {
		tag = TagImageToImage
	}
	model, err := PickModel(models, asNonEmptyString(payload["model"]), tag)
	if err != nil {
		s.writeMediaError(w, err)
		return
	}

	sizeStr, err := CheckSize(asNonEmptyString(payload["size"]))
	if err != nil {
		s.writeMediaError(w, err)
		return
	}

	count := 1
	if rawN, ok := payload["n"]; ok && rawN != nil && rawN != "" {
		n, okInt := toIntVal(rawN)
		if !okInt {
			s.writeMediaError(w, &MediaError{Code: CodeInvalidArgs, Message: "n 必须是整数 1"})
			return
		}
		count = n
	}

	var reqBody map[string]any
	if kind == "edit" {
		rawImgs := extractRawImages(payload)
		if len(rawImgs) == 0 {
			s.writeMediaError(w, &MediaError{Code: CodeInvalidArgs, Message: "改图要带 image"})
			return
		}
		resolved := make([]string, 0, len(rawImgs))
		for _, img := range rawImgs {
			dataURL, imgErr := ResolveInputImage(r.Context(), img, s.checkPublicInputURLs)
			if imgErr != nil {
				s.writeMediaError(w, imgErr)
				return
			}
			resolved = append(resolved, dataURL)
		}
		reqBody, err = BuildEditBody(model.ID, prompt, sizeStr, resolved)
	} else {
		reqBody, err = BuildImageBody(model.ID, prompt, sizeStr, count)
	}
	if err != nil {
		s.writeMediaError(w, err)
		return
	}

	respFormat := strings.ToLower(strings.TrimSpace(asNonEmptyString(payload["response_format"])))
	if respFormat == "" {
		respFormat = "url"
	}
	if respFormat != "url" && respFormat != "b64_json" {
		s.writeMediaError(w, &MediaError{Code: CodeInvalidArgs, Message: fmt.Sprintf("response_format 只能是 url 或 b64_json（给定 %q）", respFormat)})
		return
	}

	// Per-key minute rate limit.
	if allowed, waitSec := s.rateLimiter.Allow(caller.KeyID, cfg.ImageMaxPerMinute); !allowed {
		w.Header().Set("Retry-After", strconv.Itoa(waitSec))
		writeError(w, http.StatusTooManyRequests,
			fmt.Sprintf("媒体请求太频繁：每 Key 每分钟的生图上限已用尽，请 %d 秒后再试", waitSec),
			"rate_limit_error")
		return
	}

	// Daily per-key credit cap.
	if ok, why := s.creditTracker.Allow(caller.KeyID, CostImageEstimate, cfg.DailyCreditsPerKey); !ok {
		s.writeMediaError(w, &MediaError{Code: CodeNoCredit, Message: why})
		return
	}

	// Global media concurrency semaphore (non-blocking, matching wb_proxy.py).
	if !s.acquireMediaSlot() {
		writeError(w, http.StatusServiceUnavailable,
			fmt.Sprintf("media slots busy (%d in flight); retry shortly", s.maxMediaSlots),
			"server_error")
		return
	}
	defer s.releaseMediaSlot()

	endpointPath := ImageGenerationsPath
	if kind == "edit" {
		endpointPath = ImageEditsPath
	}

	excluded := make(map[string]bool)
	for tried := 0; tried < MediaRotateMax; tried++ {
		acc, pickErr := s.pickAccount(realm, model.ID, caller.AllowedAccounts, excluded)
		if pickErr != nil {
			s.writeMediaError(w, pickErr)
			return
		}
		snap := acc.Snapshot()
		startedAt := s.nowFunc()

		rawResp, postErr := s.postUpstream(r.Context(), snap, cfg, endpointPath, reqBody, ImageTimeout, "image")
		if postErr != nil {
			s.noteAccountFailure(acc, postErr, model.ID)
			var me *MediaError
			if errors.As(postErr, &me) {
				restricted := me.Code == CodeAuth && protocol.RestrictionIsAccountLevel(firstNonEmpty(me.Detail, me.Message))
				if !restricted && isRetryableMediaCode(me.Code) && tried+1 < MediaRotateMax {
					excluded[snap.UID] = true
					continue
				}
			}
			s.writeMediaError(w, postErr)
			return
		}

		outcome, parseErr := ParseImageResponse(rawResp)
		if parseErr != nil {
			s.noteAccountFailure(acc, parseErr, model.ID)
			s.writeMediaError(w, parseErr)
			return
		}

		s.pool.NoteSuccess(snap.UID, model.ID)
		if outcome.Credit != nil {
			s.creditTracker.Add(caller.KeyID, *outcome.Credit)
		}
		s.recordUsage(model.ID, outcome.Credit, "image", startedAt, snap, realm, caller.KeyID)

		respBody := s.buildImageResponseBody(r.Context(), outcome, model.ID, kind, respFormat, snap)
		writeJSON(w, http.StatusOK, respBody)
		return
	}

	writeError(w, http.StatusBadGateway, "media request failed on every account", "server_error")
}

func (s *Service) buildImageResponseBody(ctx context.Context, outcome *ImageOutcome, modelID, mode, respFormat string, snap account.AccountSnapshot) map[string]any {
	item := make(map[string]any)
	if outcome.URL != "" {
		item["url"] = outcome.URL
	}
	if outcome.B64 != "" {
		item["b64_json"] = outcome.B64
	}
	if outcome.RevisedPrompt != "" {
		item["revised_prompt"] = outcome.RevisedPrompt
	}

	degraded := ""
	if respFormat == "b64_json" && outcome.URL != "" && outcome.B64 == "" {
		data, err := s.fetchArtifactBytes(ctx, snap, outcome.URL, ImageTimeout)
		if err != nil {
			degraded = fmt.Sprintf("（要 b64_json 但转码失败，已退回 url：%v）", err)
		} else {
			item["b64_json"] = base64.StdEncoding.EncodeToString(data)
			delete(item, "url")
		}
	}

	created := outcome.Created
	if created <= 0 {
		created = s.nowFunc().Unix()
	}
	body := map[string]any{
		"created": created,
		"model":   modelID,
		"mode":    mode,
		"data":    []map[string]any{item},
	}
	if outcome.Credit != nil {
		body["credit"] = *outcome.Credit
	}
	if _, hasURL := item["url"]; hasURL {
		body["hint"] = "COS 签名 URL 约 24 小时失效；要长期保留请及时下载。" + degraded
	} else if degraded != "" {
		body["hint"] = degraded
	}
	return body
}

// HandleVideoGenerations handles POST /v1/videos/generations (and /v1/videos).
func (s *Service) HandleVideoGenerations(w http.ResponseWriter, r *http.Request) {
	cfg := s.currentConfig()
	if !cfg.Enabled {
		writeError(w, http.StatusNotFound, "not found", "invalid_request_error")
		return
	}
	s.tasks.SetConcurrency(cfg.VideoConcurrency)

	if s.tasks.PendingCount() >= s.tasks.MaxPending() {
		s.writeMediaError(w, &MediaError{
			Code:    CodeQueueFull,
			Message: fmt.Sprintf("生视频队列已满（%d 条在排队）；等一会儿再试，或先减少并发", s.tasks.PendingCount()),
		})
		return
	}

	payload, err := readJSONBody(r, MediaMaxPayloadBytes)
	if err != nil {
		s.writeMediaError(w, err)
		return
	}

	caller := CallerFromContext(r.Context())
	realm, err := resolveRealm(caller, cfg)
	if err != nil {
		s.writeMediaError(w, err)
		return
	}

	models, err := s.mediaCatalog(r.Context(), realm, cfg)
	if err != nil {
		s.writeMediaError(w, err)
		return
	}

	refImgs := extractReferenceList(payload, "reference_images")
	wantsImage := asNonEmptyString(payload["image"]) != "" || asNonEmptyString(payload["input_reference"]) != "" || len(refImgs) > 0
	tag := TagTextToVideo
	if wantsImage {
		tag = TagImageToVideo
	}
	model, err := PickModel(models, asNonEmptyString(payload["model"]), tag)
	if err != nil {
		s.writeMediaError(w, err)
		return
	}

	// Clone payload to normalize image inputs without mutating caller map.
	reqCopy := make(map[string]any, len(payload))
	for k, v := range payload {
		reqCopy[k] = v
	}
	if rawImg := firstNonEmpty(asNonEmptyString(reqCopy["image"]), asNonEmptyString(reqCopy["input_reference"])); rawImg != "" {
		norm, imgErr := ResolveInputImage(r.Context(), rawImg, s.checkPublicInputURLs)
		if imgErr != nil {
			s.writeMediaError(w, imgErr)
			return
		}
		reqCopy["image"] = norm
	}
	if len(refImgs) > 0 {
		normRefs := make([]string, 0, len(refImgs))
		for _, img := range refImgs {
			norm, imgErr := ResolveInputImage(r.Context(), img, s.checkPublicInputURLs)
			if imgErr != nil {
				s.writeMediaError(w, imgErr)
				return
			}
			normRefs = append(normRefs, norm)
		}
		reqCopy["reference_images"] = normRefs
	}

	var genCopy *VideoGenerationConfig
	if model.VideoGeneration != nil {
		cp := *model.VideoGeneration
		genCopy = &cp
	}
	if lo, hi, ok := s.getLearnedRange(realm, model.ID); ok {
		if genCopy == nil {
			genCopy = &VideoGenerationConfig{}
		}
		genCopy.MinSeconds = &lo
		genCopy.MaxSeconds = &hi
	}

	params, err := ResolveVideoParams(reqCopy, genCopy, cfg.VideoMaxDuration)
	if err != nil {
		s.writeMediaError(w, err)
		return
	}
	reqBody, err := BuildVideoBody(model.ID, reqCopy, params)
	if err != nil {
		s.writeMediaError(w, err)
		return
	}

	costHint := CostVideoPerSecCeiling * float64(params.Seconds)
	if ok, why := s.creditTracker.Allow(caller.KeyID, costHint, cfg.DailyCreditsPerKey); !ok {
		s.writeMediaError(w, &MediaError{Code: CodeNoCredit, Message: why})
		return
	}

	// Queue locally when video concurrency is at capacity (zero credits spent).
	if s.tasks.ActiveCount() >= s.tasks.Concurrency() {
		queued := s.tasks.CreatePending(model.ID, params, reqBody, realm, caller.KeyID)
		pub := s.publicTaskFor(queued)
		pub.QueuePosition = s.tasks.QueuePosition(queued.ID)
		pub.Hint = fmt.Sprintf("已进入队列，未提交上游、未扣积分；轮询 GET /v1/media/tasks/%s 查看进度", queued.ID)
		writeJSON(w, http.StatusAccepted, pub)
		return
	}

	if !s.acquireMediaSlot() {
		writeError(w, http.StatusServiceUnavailable,
			fmt.Sprintf("media slots busy (%d in flight); retry shortly", s.maxMediaSlots),
			"server_error")
		return
	}
	defer s.releaseMediaSlot()

	// Prefer accounts not currently running another video task.
	busy := s.tasks.BusyAccounts()
	var acc *account.Account
	if len(busy) > 0 {
		acc, _ = s.pickAccount(realm, model.ID, caller.AllowedAccounts, busy)
	}
	if acc == nil {
		acc, err = s.pickAccount(realm, model.ID, caller.AllowedAccounts, nil)
		if err != nil {
			s.writeMediaError(w, err)
			return
		}
	}

	snap := acc.Snapshot()
	rawResp, postErr := s.postUpstream(r.Context(), snap, cfg, VideoGenerationsPath, reqBody, VideoSubmitTimeout, "submit")
	if postErr != nil {
		s.noteAccountFailure(acc, postErr, model.ID)
		var me *MediaError
		if errors.As(postErr, &me) && me.Code == CodeRejected {
			if lo, hi, ok := ParseSupportedSecondsRange(firstNonEmpty(me.Detail, me.Message)); ok {
				s.setLearnedRange(realm, model.ID, lo, hi)
			}
		}
		s.writeMediaError(w, postErr)
		return
	}

	upstreamID, parseErr := ParseVideoSubmission(rawResp)
	if parseErr != nil {
		s.noteAccountFailure(acc, parseErr, model.ID)
		s.writeMediaError(w, parseErr)
		return
	}

	s.pool.NoteSuccess(snap.UID, model.ID)
	task := s.tasks.Create(model.ID, params, snap.UID, reqBody, upstreamID, realm, caller.KeyID, "")

	waitVal := strings.ToLower(strings.TrimSpace(firstNonEmpty(r.URL.Query().Get("wait"), asNonEmptyString(payload["wait"]))))
	if waitVal == "1" || waitVal == "true" || waitVal == "yes" {
		if done := s.tasks.Wait(r.Context(), task.ID, s.tasks.pollTimeout); done != nil {
			task = done
		}
	}

	writeJSON(w, http.StatusAccepted, s.publicTaskFor(task))
}

// HandleMediaModels handles GET /v1/media/models.
// Intentionally works even when media.enabled == false (matching wb_proxy.py).
func (s *Service) HandleMediaModels(w http.ResponseWriter, r *http.Request) {
	cfg := s.currentConfig()
	realm := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("realm")))
	if realm == "" {
		realm = cfg.Realm
	}
	if realm != "cn" && realm != "intl" {
		writeError(w, http.StatusBadRequest, "realm must be one of cn, intl", "invalid_request_error")
		return
	}

	models, err := s.mediaCatalog(r.Context(), realm, cfg)
	if err != nil {
		s.writeMediaError(w, err)
		return
	}
	tagFilter := strings.TrimSpace(r.URL.Query().Get("tag"))
	if tagFilter != "" {
		filtered := make([]MediaModel, 0, len(models))
		for _, m := range models {
			for _, t := range m.Tags {
				if t == tagFilter {
					filtered = append(filtered, m)
					break
				}
			}
		}
		models = filtered
	}

	// Annotate pricing hints matching wb_proxy.py _get_media_models.
	for i := range models {
		isVideo := false
		for _, t := range models[i].Tags {
			if t == TagTextToVideo || t == TagImageToVideo {
				isVideo = true
				break
			}
		}
		if !isVideo {
			est := CostImageEstimate
			measured := false
			models[i].CreditPerImage = &est
			models[i].CreditPerImageMeasured = &measured
		} else {
			ceil := CostVideoPerSecCeiling
			models[i].CreditPerSecondCeiling = &ceil
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"realm":    realm,
		"enabled":  cfg.Enabled,
		"identity": cfg.Identity,
		"models":   models,
	})
}

// HandleMediaTasks handles:
//   - GET  /v1/media/tasks
//   - GET  /v1/media/tasks/<id>           (also GET /v1/videos/<id>)
//   - POST /v1/media/tasks/<id>/cancel    (also POST /v1/videos/<id>/cancel)
//   - GET  /v1/media/tasks/<id>/content   (also GET /v1/videos/<id>/content)
func (s *Service) HandleMediaTasks(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path

	var rest string
	switch {
	case path == "/v1/media/tasks" || path == "/v1/media/tasks/":
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
			return
		}
		s.handleListTasks(w, r)
		return
	case strings.HasPrefix(path, "/v1/media/tasks/"):
		rest = strings.Trim(strings.TrimPrefix(path, "/v1/media/tasks/"), "/")
	case strings.HasPrefix(path, "/v1/videos/"):
		rest = strings.Trim(strings.TrimPrefix(path, "/v1/videos/"), "/")
	default:
		writeError(w, http.StatusNotFound, "not found", "invalid_request_error")
		return
	}

	if rest == "" {
		writeError(w, http.StatusNotFound, "not found", "invalid_request_error")
		return
	}

	if strings.HasSuffix(rest, "/cancel") {
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
			return
		}
		taskID := strings.Trim(strings.TrimSuffix(rest, "/cancel"), "/")
		s.handleCancelTask(w, r, taskID)
		return
	}

	if strings.HasSuffix(rest, "/content") {
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
			return
		}
		taskID := strings.Trim(strings.TrimSuffix(rest, "/content"), "/")
		s.handleTaskContent(w, r, taskID)
		return
	}

	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
		return
	}
	taskID := strings.Split(rest, "/")[0]
	s.handleGetTask(w, r, taskID)
}

func (s *Service) handleListTasks(w http.ResponseWriter, r *http.Request) {
	caller := CallerFromContext(r.Context())
	limit := 50
	if rawLimit := strings.TrimSpace(r.URL.Query().Get("limit")); rawLimit != "" {
		if n, err := strconv.Atoi(rawLimit); err == nil && n > 0 {
			limit = n
		}
	}
	rows := s.tasks.List(limit)
	out := make([]PublicTask, 0, len(rows))
	for _, t := range rows {
		if taskVisible(t, caller) {
			out = append(out, s.publicTaskFor(t))
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"tasks": out,
		"stats": s.tasks.Stats(),
	})
}

func (s *Service) handleGetTask(w http.ResponseWriter, r *http.Request, taskID string) {
	caller := CallerFromContext(r.Context())
	t := s.tasks.Get(taskID)
	if !taskVisible(t, caller) {
		writeError(w, http.StatusNotFound, fmt.Sprintf("no such task: %s", taskID), "invalid_request_error")
		return
	}
	writeJSON(w, http.StatusOK, s.publicTaskFor(t))
}

func (s *Service) handleCancelTask(w http.ResponseWriter, r *http.Request, taskID string) {
	caller := CallerFromContext(r.Context())
	t := s.tasks.Get(taskID)
	if !taskVisible(t, caller) {
		writeError(w, http.StatusNotFound, fmt.Sprintf("no such task: %s", taskID), "invalid_request_error")
		return
	}
	if !s.tasks.Cancel(taskID) {
		writeError(w, http.StatusConflict,
			fmt.Sprintf("任务当前状态为 %s，无法取消。", t.Status),
			"invalid_request_error")
		return
	}
	writeJSON(w, http.StatusOK, s.publicTaskFor(s.tasks.Get(taskID)))
}

func (s *Service) handleTaskContent(w http.ResponseWriter, r *http.Request, taskID string) {
	q := r.URL.Query()
	index := 0
	if rawIdx := strings.TrimSpace(q.Get("i")); rawIdx != "" {
		if n, err := strconv.Atoi(rawIdx); err == nil && n >= 0 {
			index = n
		}
	}
	token := q.Get("t")
	if !s.tasks.Verify(taskID, index, token) {
		caller := CallerFromContext(r.Context())
		if caller.KeyID == "" && !caller.IsPanel && token != "" {
			writeError(w, http.StatusUnauthorized, "missing or invalid download token", "authentication_error")
			return
		}
		if !taskVisible(s.tasks.Get(taskID), caller) {
			writeError(w, http.StatusNotFound, "no content for this task", "invalid_request_error")
			return
		}
	}

	filePath := s.tasks.ContentPath(taskID, index)
	if filePath == "" {
		writeError(w, http.StatusNotFound, "no content for this task (yet)", "invalid_request_error")
		return
	}
	data, err := os.ReadFile(filePath)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("cannot read artifact: %v", err), "server_error")
		return
	}
	filename := fmt.Sprintf("%s-%d.mp4", safeToken(taskID), index)
	filename = safeFilenameRe.ReplaceAllString(filename, "_")
	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Service) publicTaskFor(t *Task) PublicTask {
	if t == nil {
		return PublicTask{Object: "video"}
	}
	contentURL := ""
	if len(t.Videos) > 0 {
		tok := s.tasks.Sign(t.ID, 0, DefaultSignTTLSeconds)
		contentURL = fmt.Sprintf("/v1/media/tasks/%s/content?i=0&t=%s", t.ID, tok)
	}
	return ToPublicTask(t, contentURL)
}

func taskVisible(t *Task, caller CallerInfo) bool {
	if t == nil {
		return false
	}
	if caller.IsPanel {
		return true
	}
	return t.Key == caller.KeyID
}

// -----------------------------------------------------------------------------
// Upstream execution helpers (using upstream.ClientPool)
// -----------------------------------------------------------------------------

func (s *Service) currentConfig() MediaConfig {
	return s.configFunc()
}

func (s *Service) mediaCatalog(ctx context.Context, realm string, cfg MediaConfig) ([]MediaModel, error) {
	s.catalogMu.RLock()
	cached := s.catalogRaw[realm]
	s.catalogMu.RUnlock()

	if cached == nil {
		acc, err := s.pickAccount(realm, "", nil, nil)
		if err != nil {
			return nil, &MediaError{Code: CodeNoRoute, Message: "该区没有可用账号，读不到媒体目录"}
		}
		snap := acc.Snapshot()
		raw, getErr := s.getUpstreamJSON(ctx, snap, cfg, ConfigPath, ConfigTimeout)
		if getErr != nil {
			return nil, getErr
		}
		s.catalogMu.Lock()
		s.catalogRaw[realm] = raw
		s.catalogMu.Unlock()
		cached = raw
	}

	models := ExtractMediaModels(cached)
	if len(models) == 0 {
		return nil, &MediaError{Code: CodeNoMediaModel, Message: "该区目录里没有任何媒体模型（该账号可能没有生图权限）"}
	}
	return models, nil
}

func (s *Service) pickAccount(realm, modelID string, allowed, exclude map[string]bool) (*account.Account, error) {
	if s.pool == nil {
		return nil, &MediaError{Code: CodeUpstream, Message: "账号池未初始化"}
	}
	if hold := s.pool.RestrictionHoldRemaining(realm); hold > 0 {
		return nil, &MediaError{
			Code:    CodeRateLimit,
			Message: fmt.Sprintf("上游账号级限制生效中（整池暂停），%d 秒后再试", int(hold.Seconds())+1),
		}
	}
	acc := s.pool.PickForSession(realm, "", modelID, exclude, nil, allowed, 0)
	if acc == nil {
		return nil, &MediaError{Code: CodeUpstream, Message: fmt.Sprintf("没有可用账号跑这次媒体请求（realm=%s）", realm)}
	}
	// Media tasks manage their own concurrency semaphore; release chat Inflight slot immediately so it never leaks.
	s.pool.ReleaseSlot(acc.UID)
	return acc, nil
}

func (s *Service) upstreamURL(snap account.AccountSnapshot, cfg MediaConfig, path string) string {
	mediaProduct := cfg.Identity
	if mediaProduct == "" {
		mediaProduct = snap.Product
	}
	base, _ := s.upstreamBaseFunc(snap.Realm, mediaProduct)
	return strings.TrimRight(base, "/") + path
}

func (s *Service) buildHeaders(snap account.AccountSnapshot, cfg MediaConfig) []upstream.HeaderPair {
	meta := s.runtimeMetaFunc()
	return BuildMediaHeaders(MediaHeaderOpts{
		Account:       snap,
		MediaIdentity: cfg.Identity,
		PrivateData:   meta.PrivateData,
		DeviceToken:   meta.DeviceToken,
		Versions:      meta.Versions,
	})
}

func (s *Service) postUpstream(ctx context.Context, snap account.AccountSnapshot, cfg MediaConfig, path string, body map[string]any, timeout time.Duration, phase string) (map[string]any, error) {
	rawReq, err := json.Marshal(body)
	if err != nil {
		return nil, &MediaError{Code: CodeInvalidArgs, Message: fmt.Sprintf("序列化请求体失败：%v", err)}
	}
	targetURL := s.upstreamURL(snap, cfg, path)
	headers := s.buildHeaders(snap, cfg)

	resp, err := s.clients.Do(ctx, snap.UID, snap.Proxy, http.MethodPost, targetURL, rawReq, headers, timeout)
	if err != nil {
		return nil, &MediaError{Code: CodeUpstream, Message: fmt.Sprintf("媒体请求失败：%v", err), Detail: err.Error()}
	}
	defer func() { _ = resp.Body.Close() }()

	respBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, 32*1024*1024))
	if readErr != nil {
		return nil, &MediaError{Code: CodeUpstream, Message: fmt.Sprintf("读取媒体响应失败：%v", readErr), Detail: readErr.Error()}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, DescribeMediaFailure(resp.StatusCode, string(respBytes), phase)
	}

	var parsed map[string]any
	dec := json.NewDecoder(bytes.NewReader(respBytes))
	dec.UseNumber()
	if err := dec.Decode(&parsed); err != nil || parsed == nil {
		snippet := string(respBytes)
		if len(snippet) > 200 {
			snippet = snippet[:200]
		}
		return nil, &MediaError{Code: CodeUpstream, Message: fmt.Sprintf("上游返回的不是 JSON：%s", snippet)}
	}
	return parsed, nil
}

func (s *Service) getUpstreamJSON(ctx context.Context, snap account.AccountSnapshot, cfg MediaConfig, path string, timeout time.Duration) (map[string]any, error) {
	targetURL := s.upstreamURL(snap, cfg, path)
	headers := s.buildHeaders(snap, cfg)

	resp, err := s.clients.Do(ctx, snap.UID, snap.Proxy, http.MethodGet, targetURL, nil, headers, timeout)
	if err != nil {
		return nil, &MediaError{Code: CodeUpstream, Message: fmt.Sprintf("读取产品配置失败：%v", err)}
	}
	defer func() { _ = resp.Body.Close() }()

	respBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, 16*1024*1024))
	if readErr != nil {
		return nil, &MediaError{Code: CodeUpstream, Message: fmt.Sprintf("读取产品配置响应失败：%v", readErr)}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, DescribeMediaFailure(resp.StatusCode, string(respBytes), "config")
	}

	var parsed map[string]any
	dec := json.NewDecoder(bytes.NewReader(respBytes))
	dec.UseNumber()
	if err := dec.Decode(&parsed); err != nil || parsed == nil {
		return nil, &MediaError{Code: CodeUpstream, Message: "产品配置不是 JSON"}
	}
	return parsed, nil
}

func (s *Service) fetchArtifactBytes(ctx context.Context, snap account.AccountSnapshot, artifactURL string, timeout time.Duration) ([]byte, error) {
	resp, err := s.clients.Do(ctx, snap.UID, snap.Proxy, http.MethodGet, artifactURL, nil, nil, timeout)
	if err != nil {
		return nil, &MediaError{Code: CodeUpstream, Message: fmt.Sprintf("读取产物失败：%v", err)}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &MediaError{Code: CodeUpstream, Message: fmt.Sprintf("读取产物失败（HTTP %d）：%s", resp.StatusCode, artifactURL), Status: resp.StatusCode}
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, &MediaError{Code: CodeUpstream, Message: fmt.Sprintf("读取产物流失败：%v", err)}
	}
	if len(data) == 0 {
		return nil, &MediaError{Code: CodeEmptyResult, Message: fmt.Sprintf("产物是空的：%s", artifactURL)}
	}
	return data, nil
}

func (s *Service) pollUpstreamVideoTask(ctx context.Context, accountUID, upstreamID string) (*VideoPollResult, error) {
	if s.pool == nil {
		return nil, &MediaError{Code: CodeAccountLost, Message: "提交该任务的账号当前不可用，上游任务可能仍在进行且已扣费"}
	}
	acc := s.pool.Get(accountUID)
	if acc == nil {
		return nil, &MediaError{Code: CodeAccountLost, Message: "提交该任务的账号当前不可用，上游任务可能仍在进行且已扣费"}
	}
	cfg := s.currentConfig()
	raw, err := s.postUpstream(ctx, acc.Snapshot(), cfg, VideoTasksPath, map[string]any{"task_id": upstreamID}, VideoPollRequestTimeout, "poll")
	if err != nil {
		return nil, err
	}
	return ParseVideoTask(raw)
}

func (s *Service) downloadUpstreamVideo(ctx context.Context, accountUID, videoURL, outDir string, index int) (string, error) {
	var snap account.AccountSnapshot
	if s.pool != nil {
		if acc := s.pool.Get(accountUID); acc != nil {
			snap = acc.Snapshot()
		}
	}
	data, err := s.fetchArtifactBytes(ctx, snap, videoURL, VideoDownloadTimeout)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return "", &MediaError{Code: CodeUpstream, Message: fmt.Sprintf("创建产物目录失败：%v", err)}
	}
	stamp := s.nowFunc().Format("20060102-150405")
	fileName := fmt.Sprintf("video-%s-%s-%d.mp4", stamp, safeToken(accountUID), index)
	fullPath := filepath.Join(outDir, fileName)
	if err := os.WriteFile(fullPath, data, 0o644); err != nil {
		return "", &MediaError{Code: CodeUpstream, Message: fmt.Sprintf("写入产物失败：%v", err)}
	}
	return fullPath, nil
}

func (s *Service) submitWaitingVideoTask(ctx context.Context, task *Task, sub WaitingSubmission) (*SubmitOutcome, error) {
	cfg := s.currentConfig()
	busy := s.tasks.BusyAccounts()
	var acc *account.Account
	var err error
	if len(busy) > 0 {
		acc, _ = s.pickAccount(sub.Realm, sub.Model, nil, busy)
	}
	if acc == nil {
		acc, err = s.pickAccount(sub.Realm, sub.Model, nil, nil)
		if err != nil {
			return nil, err
		}
	}
	snap := acc.Snapshot()
	raw, postErr := s.postUpstream(ctx, snap, cfg, VideoGenerationsPath, sub.Body, VideoSubmitTimeout, "submit")
	if postErr != nil {
		s.noteAccountFailure(acc, postErr, sub.Model)
		return nil, postErr
	}
	upstreamID, parseErr := ParseVideoSubmission(raw)
	if parseErr != nil {
		s.noteAccountFailure(acc, parseErr, sub.Model)
		return nil, parseErr
	}
	s.pool.NoteSuccess(snap.UID, sub.Model)
	return &SubmitOutcome{
		UpstreamID: upstreamID,
		AccountUID: snap.UID,
	}, nil
}

func (s *Service) onVideoTaskFinish(task *Task) {
	if task == nil {
		return
	}
	if task.Credit != nil && *task.Credit > 0 {
		s.creditTracker.Add(task.Key, *task.Credit)
	}
	if s.usageWriter != nil && task.Status == StatusCompleted {
		var snap account.AccountSnapshot
		if s.pool != nil {
			if acc := s.pool.Get(task.Account); acc != nil {
				snap = acc.Snapshot()
			}
		}
		createdAt := time.Unix(task.CreatedAt, 0)
		s.recordUsage(task.Model, task.Credit, "video", createdAt, snap, task.Realm, task.Key)
	}
}

func (s *Service) noteAccountFailure(acc *account.Account, err error, modelID string) {
	if acc == nil || s.pool == nil {
		return
	}
	var me *MediaError
	if !errors.As(err, &me) {
		return
	}
	if me.Code == CodeRejected || me.Code == CodeInvalidArgs || me.Code == CodeNoMediaModel {
		return
	}
	detail := firstNonEmpty(me.Detail, me.Message)
	if me.Code == CodeAuth && protocol.RestrictionIsAccountLevel(detail) {
		meta := s.runtimeMetaFunc()
		s.pool.NoteRestricted(acc.UID, detail, meta.RestrictionHoldSec)
		return
	}
	if me.Code == CodeNoCredit {
		s.pool.NoteBalanceCooled(acc.UID, detail)
		return
	}
	if me.Code == CodeRateLimit {
		s.pool.NoteModelRateLimit(acc.UID, modelID, detail, 0, false)
		return
	}
	// Billable failures cool down only this media model, never chat models.
	s.pool.NoteModelRateLimit(acc.UID, modelID, detail, float64(s.nowFunc().Unix()+60), false)
}

func (s *Service) recordUsage(modelID string, credit *float64, kind string, startedAt time.Time, snap account.AccountSnapshot, realm, keyID string) {
	if s.usageWriter == nil {
		return
	}
	elapsed := s.nowFunc().Sub(startedAt).Milliseconds()
	if elapsed < 0 {
		elapsed = 0
	}
	var c float64
	if credit != nil {
		c = *credit
	}
	s.usageWriter.Record(usage.Row{
		At:        float64(s.nowFunc().UnixNano()) / 1e9,
		ISO:       s.nowFunc().Format("2006-01-02T15:04:05"),
		Model:     modelID,
		Stream:    false,
		Outcome:   "completed",
		Kind:      kind,
		ElapsedMS: &elapsed,
		Credit:    c,
		Account:   snap.UID,
		ProxySlot: snap.ProxySlot,
		ProxyExit: upstream.EgressExitLabel(snap.Proxy),
		Realm:     realm,
		Key:       keyID,
	})
}

func (s *Service) acquireMediaSlot() bool {
	select {
	case s.mediaSlots <- struct{}{}:
		s.inflight.Add(1)
		return true
	default:
		return false
	}
}

func (s *Service) releaseMediaSlot() {
	select {
	case <-s.mediaSlots:
		s.inflight.Add(-1)
	default:
	}
}

func (s *Service) getLearnedRange(realm, modelID string) (int, int, bool) {
	s.learnedRangeMu.RLock()
	defer s.learnedRangeMu.RUnlock()
	r, ok := s.learnedRanges[realm+"|"+modelID]
	return r[0], r[1], ok
}

func (s *Service) setLearnedRange(realm, modelID string, lo, hi int) {
	s.learnedRangeMu.Lock()
	s.learnedRanges[realm+"|"+modelID] = [2]int{lo, hi}
	s.learnedRangeMu.Unlock()
}

func (s *Service) writeMediaError(w http.ResponseWriter, err error) {
	var me *MediaError
	if !errors.As(err, &me) {
		writeError(w, http.StatusBadGateway, err.Error(), "server_error")
		return
	}
	status, errType := mediaErrorHTTPStatus(me.Code)
	msg := me.Message
	if msg == "" {
		msg = me.Code
	}
	if me.Code == CodeRejected || me.Code == CodeInvalidArgs || me.Code == CodeNoMediaModel {
		msg += "（本次未扣积分，改完参数可立即重试）"
	}
	writeError(w, status, msg, errType)
}

func mediaErrorHTTPStatus(code string) (int, string) {
	switch code {
	case CodeInvalidArgs, CodeNoMediaModel, CodeRejected:
		return http.StatusBadRequest, "invalid_request_error"
	case CodeNoRoute:
		return http.StatusNotFound, "invalid_request_error"
	case CodeNoCredit:
		return http.StatusPaymentRequired, "insufficient_quota"
	case CodeRateLimit, CodeQueueFull:
		return http.StatusTooManyRequests, "rate_limit_error"
	case CodeAuth, CodeUpstream, CodeEmptyResult:
		return http.StatusBadGateway, "server_error"
	default:
		return http.StatusBadGateway, "server_error"
	}
}

func isRetryableMediaCode(code string) bool {
	switch code {
	case CodeAuth, CodeRateLimit, CodeNoCredit, CodeUpstream:
		return true
	default:
		return false
	}
}

// -----------------------------------------------------------------------------
// Request parsing helpers (JSON & multipart/form-data for /v1/images/edits)
// -----------------------------------------------------------------------------

func readJSONBody(r *http.Request, maxBytes int64) (map[string]any, error) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBytes+1))
	if err != nil {
		return nil, &MediaError{Code: CodeInvalidArgs, Message: "读取请求体失败：" + err.Error()}
	}
	if int64(len(raw)) > maxBytes {
		return nil, &MediaError{Code: CodeInvalidArgs, Message: fmt.Sprintf("请求体超过上限（%d 字节）", maxBytes)}
	}
	var payload map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&payload); err != nil || payload == nil {
		return nil, &MediaError{Code: CodeInvalidArgs, Message: "invalid JSON body"}
	}
	return payload, nil
}

func parseImageEditRequest(r *http.Request, maxBytes int64) (map[string]any, error) {
	ct := r.Header.Get("Content-Type")
	mediaType, _, _ := mime.ParseMediaType(ct)
	if !strings.EqualFold(mediaType, "multipart/form-data") {
		return readJSONBody(r, maxBytes)
	}

	r.Body = http.MaxBytesReader(nil, r.Body, maxBytes)
	if err := r.ParseMultipartForm(maxBytes); err != nil {
		return nil, &MediaError{Code: CodeInvalidArgs, Message: fmt.Sprintf("解析 multipart/form-data 失败：%v", err)}
	}
	if r.MultipartForm != nil {
		defer func() { _ = r.MultipartForm.RemoveAll() }()
	}

	payload := make(map[string]any)
	for _, field := range []string{"prompt", "model", "size", "n", "response_format"} {
		if vals := r.MultipartForm.Value[field]; len(vals) > 0 {
			payload[field] = vals[0]
		}
	}

	var images []string
	// File uploads under "image" or "image[]"
	for _, field := range []string{"image", "image[]"} {
		for _, fh := range r.MultipartForm.File[field] {
			f, err := fh.Open()
			if err != nil {
				return nil, &MediaError{Code: CodeInvalidArgs, Message: fmt.Sprintf("读取上传图片失败：%v", err)}
			}
			data, readErr := io.ReadAll(io.LimitReader(f, MaxInputImageBytes+1))
			_ = f.Close()
			if readErr != nil {
				return nil, &MediaError{Code: CodeInvalidArgs, Message: fmt.Sprintf("读取上传图片失败：%v", readErr)}
			}
			if len(data) == 0 {
				return nil, &MediaError{Code: CodeInvalidArgs, Message: "上传的输入图是空文件"}
			}
			if len(data) > MaxInputImageBytes {
				return nil, &MediaError{Code: CodeInvalidArgs, Message: fmt.Sprintf("上传的输入图 %.1f MB，超过 %.0f MB 上限", float64(len(data))/1048576.0, float64(MaxInputImageBytes)/1048576.0)}
			}
			partCT := strings.ToLower(strings.TrimSpace(strings.Split(fh.Header.Get("Content-Type"), ";")[0]))
			mimeType := ""
			if strings.HasPrefix(partCT, "image/") {
				mimeType = partCT
			} else {
				mimeType = SniffImageMIME(data, "image/png")
			}
			images = append(images, fmt.Sprintf("data:%s;base64,%s", mimeType, base64.StdEncoding.EncodeToString(data)))
		}
	}
	// Also allow string values (data URL or http(s) URL) passed in form fields "image" / "image[]".
	for _, field := range []string{"image", "image[]"} {
		for _, v := range r.MultipartForm.Value[field] {
			if strings.TrimSpace(v) != "" {
				images = append(images, v)
			}
		}
	}
	if len(images) > 0 {
		payload["image"] = images
	}
	return payload, nil
}

// -----------------------------------------------------------------------------
// Small utility functions
// -----------------------------------------------------------------------------

func resolveRealm(caller CallerInfo, cfg MediaConfig) (string, error) {
	if caller.KeyRealm != "" && caller.KeyRealm != "all" {
		if caller.KeyRealm != cfg.Realm {
			return "", &MediaError{
				Code:    CodeInvalidArgs,
				Message: fmt.Sprintf("本 Key 绑定在 %s 出口，而媒体能力配置在 %s 出口", caller.KeyRealm, cfg.Realm),
			}
		}
		return caller.KeyRealm, nil
	}
	return cfg.Realm, nil
}

func extractRawImages(payload map[string]any) []string {
	raw, ok := payload["image"]
	if !ok || raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case string:
		if strings.TrimSpace(v) != "" {
			return []string{v}
		}
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, it := range v {
			if s, ok := it.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func extractReferenceList(req map[string]any, key string) []string {
	raw := req[key]
	if raw == nil && key == "reference_images" {
		raw = req["images"]
	}
	if raw == nil {
		return nil
	}
	urlKey := "image_url"
	switch key {
	case "reference_videos":
		urlKey = "video_url"
	case "reference_audios":
		urlKey = "audio_url"
	}
	switch v := raw.(type) {
	case string:
		if s := strings.TrimSpace(v); s != "" {
			return []string{s}
		}
	case []string:
		out := make([]string, 0, len(v))
		for _, s := range v {
			if strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(v))
		for _, it := range v {
			switch item := it.(type) {
			case string:
				if s := strings.TrimSpace(item); s != "" {
					out = append(out, s)
				}
			case map[string]any:
				if s := firstNonEmpty(asNonEmptyString(item[urlKey]), asNonEmptyString(item["url"])); s != "" {
					out = append(out, s)
				}
			}
		}
		return out
	}
	return nil
}

func sizeToResolution(size string, resolutions []string, defaultRes string) (string, string, error) {
	w, h, err := ParseSize(size)
	if err != nil {
		return "", "", err
	}
	short := w
	if h < short {
		short = h
	}
	type cand struct {
		px   int
		name string
	}
	var cands []cand
	for _, name := range resolutions {
		if px, ok := resolutionLadder[strings.ToUpper(name)]; ok && px <= short {
			cands = append(cands, cand{px: px, name: name})
		}
	}
	if len(cands) == 0 {
		warn := fmt.Sprintf("size %dx%d 低于该模型的最低分辨率档（%s）；改用 %s",
			w, h, nonEmptyOr(strings.Join(resolutions, "、"), "未声明"), nonEmptyOr(defaultRes, "上游默认"))
		return defaultRes, warn, nil
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].px < cands[j].px })
	return cands[len(cands)-1].name, "", nil
}

func matchCaseInsensitive(list []string, target string) string {
	for _, item := range list {
		if item == target {
			return item
		}
	}
	for _, item := range list {
		if strings.EqualFold(item, target) {
			return item
		}
	}
	return ""
}

func coerceIntSeconds(v any) (int, bool) {
	switch x := v.(type) {
	case bool:
		return 0, false
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) || math.Trunc(x) != x {
			return 0, false
		}
		return int(x), true
	case json.Number:
		f, err := x.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f {
			return 0, false
		}
		return int(f), true
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return 0, false
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f {
			return 0, false
		}
		return int(f), true
	default:
		return 0, false
	}
}

func asNonEmptyString(v any) string {
	s, ok := v.(string)
	if !ok {
		return ""
	}
	if strings.TrimSpace(s) == "" {
		return ""
	}
	return s
}

func asStringList(v any) []string {
	list, ok := v.([]any)
	if !ok || len(list) == 0 {
		return nil
	}
	out := make([]string, 0, len(list))
	for _, it := range list {
		if s := asNonEmptyString(it); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func asIntPtr(v any) *int {
	if n, ok := toIntVal(v); ok {
		return &n
	}
	return nil
}

func asBoolPtr(v any) *bool {
	if b, ok := v.(bool); ok {
		return &b
	}
	return nil
}

func toIntVal(v any) (int, bool) {
	switch x := v.(type) {
	case bool:
		return 0, false
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return 0, false
		}
		return int(x), true
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return int(i), true
		}
		if f, err := x.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return int(f), true
		}
		return 0, false
	case string:
		if i, err := strconv.Atoi(strings.TrimSpace(x)); err == nil {
			return i, true
		}
		return 0, false
	default:
		return 0, false
	}
}

func toFloatVal(v any) (float64, bool) {
	switch x := v.(type) {
	case bool:
		return 0, false
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return 0, false
		}
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	default:
		return 0, false
	}
}

func parseStrictIntJSON(raw json.RawMessage) (int, bool) {
	if len(raw) == 0 {
		return 0, false
	}
	var b bool
	if json.Unmarshal(raw, &b) == nil {
		return 0, false
	}
	var n int
	if json.Unmarshal(raw, &n) == nil {
		return n, true
	}
	return 0, false
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func nonEmptyOr(val, fallback string) string {
	if strings.TrimSpace(val) != "" {
		return val
	}
	return fallback
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Content-Length", strconv.Itoa(buf.Len()))
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

func writeError(w http.ResponseWriter, status int, message, errType string) {
	if errType == "" {
		errType = "server_error"
	}
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message": message,
			"type":    errType,
			"code":    status,
		},
	})
}
