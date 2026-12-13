package media

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"workbuddy2api-go/internal/account"
	"workbuddy2api-go/internal/identity"
	"workbuddy2api-go/internal/upstream"
)

func headerMap(pairs []upstream.HeaderPair) map[string]string {
	m := make(map[string]string, len(pairs))
	for _, p := range pairs {
		m[p.Key] = p.Value
	}
	return m
}

func TestBuildMediaHeadersParity(t *testing.T) {
	t.Run("cn workbuddy non-enterprise with device token", func(t *testing.T) {
		pairs := BuildMediaHeaders(MediaHeaderOpts{
			Account: account.AccountSnapshot{
				UID:         "u-cn-1",
				Realm:       "cn",
				Product:     "workbuddy",
				AccessToken: "tok-cn-1",
			},
			MediaIdentity: "workbuddy",
			DeviceToken:   "dev-tok-cn",
			PrivateData:   "auto",
		})
		h := headerMap(pairs)

		if h["Content-Type"] != "application/json" {
			t.Fatalf("Content-Type = %q", h["Content-Type"])
		}
		if h["Accept"] != "application/json, text/plain, */*" {
			t.Fatalf("Accept = %q", h["Accept"])
		}
		if h["X-Requested-With"] != "XMLHttpRequest" {
			t.Fatalf("X-Requested-With = %q", h["X-Requested-With"])
		}
		if h["X-No-Enterprise-Id"] != "1" {
			t.Fatalf("X-No-Enterprise-Id = %q", h["X-No-Enterprise-Id"])
		}
		if _, hasEnt := h["X-Enterprise-Id"]; hasEnt {
			t.Fatalf("unexpected X-Enterprise-Id")
		}
		if h["X-Product"] != "SaaS" {
			t.Fatalf("X-Product = %q", h["X-Product"])
		}
		if h["X-Device-Token"] != "dev-tok-cn" {
			t.Fatalf("X-Device-Token = %q", h["X-Device-Token"])
		}
		if h["X-IDE-Type"] != "WorkBuddy" || h["X-IDE-Name"] != "WorkBuddy" {
			t.Fatalf("IDE headers = %q/%q", h["X-IDE-Type"], h["X-IDE-Name"])
		}
		if h["Authorization"] != "Bearer tok-cn-1" {
			t.Fatalf("Authorization = %q", h["Authorization"])
		}
		// Must NEVER send Origin or Referer.
		for _, forbidden := range []string{"Origin", "Referer", "X-CodeBuddy-Request", "Accept-Language", "X-API-Key"} {
			if _, exists := h[forbidden]; exists {
				t.Fatalf("forbidden header %q must not be present in media headers", forbidden)
			}
		}
	})

	t.Run("intl enterprise static api key cli identity no device token", func(t *testing.T) {
		pairs := BuildMediaHeaders(MediaHeaderOpts{
			Account: account.AccountSnapshot{
				UID:          "u-intl-2",
				Realm:        "intl",
				Product:      "workbuddy",
				AccessToken:  "ck_static_key_123",
				EnterpriseID: "ent-42",
				IsAPIKey:     true,
			},
			MediaIdentity: "cli",
			DeviceToken:   "should-not-be-sent",
		})
		h := headerMap(pairs)

		if h["Accept"] != "application/json, text/plain, */*" {
			t.Fatalf("Accept = %q", h["Accept"])
		}
		if h["X-Requested-With"] != "XMLHttpRequest" {
			t.Fatalf("X-Requested-With = %q", h["X-Requested-With"])
		}
		if h["X-IDE-Type"] != "CLI" || h["X-IDE-Name"] != "CLI" {
			t.Fatalf("expected CLI identity, got %q/%q", h["X-IDE-Type"], h["X-IDE-Name"])
		}
		if h["X-Enterprise-Id"] != "ent-42" || h["X-Tenant-Id"] != "ent-42" {
			t.Fatalf("enterprise headers = %q/%q", h["X-Enterprise-Id"], h["X-Tenant-Id"])
		}
		if _, hasNoEnt := h["X-No-Enterprise-Id"]; hasNoEnt {
			t.Fatalf("unexpected X-No-Enterprise-Id when EnterpriseID is set")
		}
		if h["X-API-Key"] != "ck_static_key_123" {
			t.Fatalf("X-API-Key = %q", h["X-API-Key"])
		}
		if _, hasDT := h["X-Device-Token"]; hasDT {
			t.Fatalf("CLI/intl must not send X-Device-Token")
		}
		if _, hasOrigin := h["Origin"]; hasOrigin {
			t.Fatalf("Origin must not be present")
		}
		if _, hasReferer := h["Referer"]; hasReferer {
			t.Fatalf("Referer must not be present")
		}
		if h["x-stainless-lang"] != "js" {
			t.Fatalf("expected CLI stainless headers")
		}
	})

	t.Run("cn cli account omits device token", func(t *testing.T) {
		pairs := BuildMediaHeaders(MediaHeaderOpts{
			Account: account.AccountSnapshot{
				UID:         "u-cn-cli",
				Realm:       "cn",
				Product:     "cli",
				AccessToken: "tok-cli",
			},
			MediaIdentity: "cli",
			DeviceToken:   "dev-tok-cn",
		})
		h := headerMap(pairs)
		if _, hasDT := h["X-Device-Token"]; hasDT {
			t.Fatalf("CN CLI must not send X-Device-Token")
		}
		if h["X-Product"] != "SaaS" {
			t.Fatalf("expected X-Product=SaaS for cn")
		}
	})
}

func TestLoadMediaConfig(t *testing.T) {
	dir := t.TempDir()
	raw := `{
		"media": {
			"enabled": true,
			"realm": "intl",
			"identity": "cli",
			"image_max_per_minute": 12,
			"video_max_duration": 20,
			"daily_credits_per_key": 500,
			"video_concurrency": 4
		}
	}`
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := LoadMediaConfig(dir)
	if !cfg.Enabled || cfg.Realm != "intl" || cfg.Identity != identity.ProductCLI {
		t.Fatalf("unexpected cfg: %+v", cfg)
	}
	if cfg.ImageMaxPerMinute != 12 || cfg.VideoMaxDuration != 20 || cfg.DailyCreditsPerKey != 500 || cfg.VideoConcurrency != 4 {
		t.Fatalf("unexpected limits: %+v", cfg)
	}

	// Also verify Python field name video_max_seconds and identity="desktop"
	pyRaw := `{"enabled":false,"identity":"desktop","video_max_seconds":10}`
	pyCfg := ParseMediaConfig([]byte(pyRaw))
	if pyCfg.Enabled || pyCfg.Identity != identity.ProductDesktop || pyCfg.VideoMaxDuration != 10 {
		t.Fatalf("unexpected pyCfg: %+v", pyCfg)
	}
}

func setupTestPool(t *testing.T, accounts ...map[string]any) (*account.Pool, string) {
	t.Helper()
	dir := t.TempDir()
	for i, acc := range accounts {
		data, err := json.Marshal(acc)
		if err != nil {
			t.Fatal(err)
		}
		name := filepath.Join(dir, "acct-"+string(rune('a'+i))+".json")
		if err := os.WriteFile(name, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	pool, err := account.NewPool(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	return pool, dir
}

func sampleCatalog() map[string]any {
	return map[string]any{
		"code": 0,
		"data": map[string]any{
			"models": []any{
				map[string]any{
					"id":   "hunyuan-image-alpha",
					"name": "Hunyuan Image",
					"tags": []any{"text-to-image"},
				},
				map[string]any{
					"id":   "hunyuan-image-alpha-edit",
					"name": "Hunyuan Edit",
					"tags": []any{"image-to-image"},
				},
				map[string]any{
					"id":   "kling-video-v3",
					"name": "Kling V3",
					"tags": []any{"text-to-video", "image-to-video"},
					"videoGeneration": map[string]any{
						"resolutions":        []any{"720P", "1080P"},
						"defaultResolution":  "720P",
						"defaultSeconds":     5,
						"minSeconds":         4,
						"maxSeconds":         15,
						"aspectRatios":       []any{"16:9", "9:16", "1:1"},
						"defaultAspectRatio": "16:9",
						"defaultEnableAudio": true,
					},
				},
				map[string]any{
					"id":   "chat-only-model",
					"name": "Chat Model",
					"tags": []any{"craft"},
				},
			},
		},
	}
}

func TestDisabledMediaReturns404FailClosed(t *testing.T) {
	pool, dir := setupTestPool(t, map[string]any{
		"uid":         "u1",
		"realm":       "cn",
		"enabled":     true,
		"accessToken": "tok-1",
		"product":     "workbuddy",
	})
	svc := NewService(ServiceOptions{
		AccountsDir: dir,
		OutDir:      filepath.Join(dir, "media"),
		Pool:        pool,
		ConfigFunc: func() MediaConfig {
			c := DefaultMediaConfig()
			c.Enabled = false
			return c
		},
	})
	defer svc.Close()
	svc.SetCatalogCache("cn", sampleCatalog())

	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/v1/images/generations", `{"prompt":"cat"}`},
		{http.MethodPost, "/v1/images/edits", `{"prompt":"cat","image":"data:image/png;base64,iVBORw0KGgo="}`},
		{http.MethodPost, "/v1/videos/generations", `{"prompt":"ocean"}`},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		rec := httptest.NewRecorder()
		svc.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s %s when disabled: status = %d, want 404 (body=%s)", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}

	// GET /v1/media/models still works when disabled and reports enabled: false.
	req := httptest.NewRequest(http.MethodGet, "/v1/media/models", nil)
	rec := httptest.NewRecorder()
	svc.HandleMediaModels(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/media/models status = %d, want 200", rec.Code)
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp["enabled"] != false {
		t.Fatalf("expected enabled=false, got %v", resp["enabled"])
	}
	models, _ := resp["models"].([]any)
	if len(models) != 3 {
		t.Fatalf("expected 3 media models (chat excluded), got %d", len(models))
	}
}

func TestImageGenerationsURLAndB64JSON(t *testing.T) {
	pngBytes := []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A, 0x01, 0x02}
	var capturedHeaders http.Header
	var capturedBody map[string]any

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case ImageGenerationsPath:
			capturedHeaders = r.Header.Clone()
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &capturedBody)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"created": 1700000000,
					"data":    []any{map[string]any{"url": srvURL + "/artifact.png"}},
					"usage":   map[string]any{"credit": 5.71},
				},
			})
		case "/artifact.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	pool, dir := setupTestPool(t, map[string]any{
		"uid":         "u-img-1",
		"realm":       "cn",
		"enabled":     true,
		"accessToken": "tok-img-1",
		"product":     "workbuddy",
	})
	svc := NewService(ServiceOptions{
		AccountsDir: dir,
		OutDir:      filepath.Join(dir, "media"),
		Pool:        pool,
		Clients:     upstream.NewClientPool(),
		ConfigFunc: func() MediaConfig {
			c := DefaultMediaConfig()
			c.Enabled = true
			return c
		},
		RuntimeMetaFunc: func() RuntimeMeta {
			return RuntimeMeta{PrivateData: "auto", DeviceToken: "dev-cn-1"}
		},
		UpstreamBaseFunc: func(realm, product string) (string, string) {
			return srv.URL, "copilot.tencent.com"
		},
	})
	defer svc.Close()
	svc.SetCatalogCache("cn", sampleCatalog())

	// 1) Default response_format=url
	req1 := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(`{"prompt":"sunset over lake","size":"1024x1024"}`))
	req1 = req1.WithContext(WithCaller(req1.Context(), CallerInfo{KeyID: "k1"}))
	rec1 := httptest.NewRecorder()
	svc.HandleImageGenerations(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("url generation status=%d body=%s", rec1.Code, rec1.Body.String())
	}
	if capturedHeaders.Get("Origin") != "" || capturedHeaders.Get("Referer") != "" {
		t.Fatalf("Origin/Referer leaked: origin=%q referer=%q", capturedHeaders.Get("Origin"), capturedHeaders.Get("Referer"))
	}
	if capturedHeaders.Get("X-Requested-With") != "XMLHttpRequest" {
		t.Fatalf("missing X-Requested-With header")
	}
	if capturedHeaders.Get("X-No-Enterprise-Id") != "1" {
		t.Fatalf("missing X-No-Enterprise-Id=1")
	}
	if capturedHeaders.Get("X-Device-Token") != "dev-cn-1" {
		t.Fatalf("missing X-Device-Token")
	}
	if capturedBody["model"] != "hunyuan-image-alpha" {
		t.Fatalf("unexpected model in upstream body: %v", capturedBody["model"])
	}
	if _, hasRF := capturedBody["response_format"]; hasRF {
		t.Fatalf("hunyuan-* must NOT include response_format in upstream body")
	}

	var out1 map[string]any
	_ = json.Unmarshal(rec1.Body.Bytes(), &out1)
	items1, _ := out1["data"].([]any)
	first1, _ := items1[0].(map[string]any)
	if first1["url"] != srvURL+"/artifact.png" {
		t.Fatalf("unexpected url: %v", first1["url"])
	}

	// 2) response_format=b64_json downloads and base64-encodes the artifact
	req2 := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(`{"prompt":"mountain","response_format":"b64_json"}`))
	req2 = req2.WithContext(WithCaller(req2.Context(), CallerInfo{KeyID: "k1"}))
	rec2 := httptest.NewRecorder()
	svc.HandleImageGenerations(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("b64 generation status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	var out2 map[string]any
	_ = json.Unmarshal(rec2.Body.Bytes(), &out2)
	items2, _ := out2["data"].([]any)
	first2, _ := items2[0].(map[string]any)
	if first2["b64_json"] != base64.StdEncoding.EncodeToString(pngBytes) {
		t.Fatalf("unexpected b64_json: %v", first2["b64_json"])
	}
	if _, hasURL := first2["url"]; hasURL {
		t.Fatalf("url should be removed when converted to b64_json")
	}
}

func TestImageEditsJSONAndMultipart(t *testing.T) {
	var lastBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != ImageEditsPath {
			http.NotFound(w, r)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &lastBody)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"data":  []any{map[string]any{"url": "https://cos.example/edited.png"}},
				"usage": map[string]any{"credit": 5.71},
			},
		})
	}))
	defer srv.Close()

	pool, dir := setupTestPool(t, map[string]any{
		"uid":         "u-edit-1",
		"realm":       "cn",
		"enabled":     true,
		"accessToken": "tok-edit-1",
		"product":     "workbuddy",
	})
	svc := NewService(ServiceOptions{
		AccountsDir: dir,
		OutDir:      filepath.Join(dir, "media"),
		Pool:        pool,
		Clients:     upstream.NewClientPool(),
		ConfigFunc: func() MediaConfig {
			c := DefaultMediaConfig()
			c.Enabled = true
			return c
		},
		UpstreamBaseFunc: func(realm, product string) (string, string) {
			return srv.URL, "copilot.tencent.com"
		},
	})
	defer svc.Close()
	svc.SetCatalogCache("cn", sampleCatalog())

	// 1) JSON edit request
	pngData := []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}
	dataURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngData)
	reqJSON := httptest.NewRequest(http.MethodPost, "/v1/images/edits", strings.NewReader(
		`{"prompt":"add snow","image":"`+dataURL+`"}`,
	))
	recJSON := httptest.NewRecorder()
	svc.HandleImageEdits(recJSON, reqJSON)
	if recJSON.Code != http.StatusOK {
		t.Fatalf("JSON edit status=%d body=%s", recJSON.Code, recJSON.Body.String())
	}
	imgs, _ := lastBody["image"].([]any)
	if len(imgs) != 1 || imgs[0] != dataURL {
		t.Fatalf("expected data URL array in upstream body, got %v", lastBody["image"])
	}

	// 2) multipart/form-data edit request
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("prompt", "make it night")
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", `form-data; name="image"; filename="input.png"`)
	h.Set("Content-Type", "image/png")
	part, err := mw.CreatePart(h)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = part.Write(pngData)
	_ = mw.Close()

	reqMP := httptest.NewRequest(http.MethodPost, "/v1/images/edits", &buf)
	reqMP.Header.Set("Content-Type", mw.FormDataContentType())
	recMP := httptest.NewRecorder()
	svc.HandleImageEdits(recMP, reqMP)
	if recMP.Code != http.StatusOK {
		t.Fatalf("multipart edit status=%d body=%s", recMP.Code, recMP.Body.String())
	}
	imgsMP, _ := lastBody["image"].([]any)
	if len(imgsMP) != 1 || imgsMP[0] != dataURL {
		t.Fatalf("expected multipart image converted to data URL, got %v", lastBody["image"])
	}

	// 3) Reject local file path (SSRF / arbitrary file read guard)
	reqBad := httptest.NewRequest(http.MethodPost, "/v1/images/edits", strings.NewReader(`{"prompt":"x","image":"/etc/passwd"}`))
	recBad := httptest.NewRecorder()
	svc.HandleImageEdits(recBad, reqBad)
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("local path should be rejected with 400, got %d", recBad.Code)
	}
}

func TestRateLimitAndDailyCredits(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"data":  []any{map[string]any{"url": "https://cos.example/ok.png"}},
				"usage": map[string]any{"credit": 6.0},
			},
		})
	}))
	defer srv.Close()

	pool, dir := setupTestPool(t, map[string]any{
		"uid":         "u-lim-1",
		"realm":       "cn",
		"enabled":     true,
		"accessToken": "tok-lim-1",
		"product":     "workbuddy",
	})
	now := time.Date(2026, 11, 19, 12, 0, 10, 0, time.UTC)
	svc := NewService(ServiceOptions{
		AccountsDir: dir,
		OutDir:      filepath.Join(dir, "media"),
		Pool:        pool,
		Clients:     upstream.NewClientPool(),
		NowFunc:     func() time.Time { return now },
		ConfigFunc: func() MediaConfig {
			return MediaConfig{
				Enabled:            true,
				Realm:              "cn",
				Identity:           identity.ProductDesktop,
				ImageMaxPerMinute:  2,
				VideoMaxDuration:   15,
				DailyCreditsPerKey: 10,
				VideoConcurrency:   3,
			}
		},
		UpstreamBaseFunc: func(realm, product string) (string, string) {
			return srv.URL, "copilot.tencent.com"
		},
	})
	defer svc.Close()
	svc.SetCatalogCache("cn", sampleCatalog())

	// First request succeeds and spends 6.0 credits.
	req1 := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(`{"prompt":"a"}`))
	req1 = req1.WithContext(WithCaller(req1.Context(), CallerInfo{KeyID: "key-a"}))
	rec1 := httptest.NewRecorder()
	svc.HandleImageGenerations(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("req1 status=%d body=%s", rec1.Code, rec1.Body.String())
	}

	// Second request hits daily credit cap (6.0 + 6.0 > 10) -> 402.
	req2 := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(`{"prompt":"b"}`))
	req2 = req2.WithContext(WithCaller(req2.Context(), CallerInfo{KeyID: "key-a"}))
	rec2 := httptest.NewRecorder()
	svc.HandleImageGenerations(rec2, req2)
	if rec2.Code != http.StatusPaymentRequired {
		t.Fatalf("req2 expected 402 daily credit cap, got %d (%s)", rec2.Code, rec2.Body.String())
	}

	// Third request with same key hits minute rate limit (limit=2) -> 429.
	req3 := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(`{"prompt":"c"}`))
	req3 = req3.WithContext(WithCaller(req3.Context(), CallerInfo{KeyID: "key-a"}))
	rec3 := httptest.NewRecorder()
	svc.HandleImageGenerations(rec3, req3)
	if rec3.Code != http.StatusTooManyRequests {
		t.Fatalf("req3 expected 429 minute rate limit, got %d (%s)", rec3.Code, rec3.Body.String())
	}
}

func TestVideoLifecyclePollDownloadContentAndPersistence(t *testing.T) {
	mp4Bytes := []byte("fake-mp4-video-content-0123456789")
	var pollCalls atomic.Int32
	var srvURL string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case VideoGenerationsPath:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"id": "up-task-99"},
			})
		case VideoTasksPath:
			n := pollCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if n < 2 {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{"status": "running"},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"status": "completed",
					"data":   []any{map[string]any{"url": srvURL + "/out.mp4"}},
					"usage":  map[string]any{"credit": 64.28},
				},
			})
		case "/out.mp4":
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write(mp4Bytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	pool, dir := setupTestPool(t, map[string]any{
		"uid":         "u-vid-1",
		"realm":       "cn",
		"enabled":     true,
		"accessToken": "tok-vid-1",
		"product":     "workbuddy",
	})
	outDir := filepath.Join(dir, "media")
	svc := NewService(ServiceOptions{
		AccountsDir:  dir,
		OutDir:       outDir,
		Pool:         pool,
		Clients:      upstream.NewClientPool(),
		PollInterval: 15 * time.Millisecond,
		PollTimeout:  5 * time.Second,
		ConfigFunc: func() MediaConfig {
			c := DefaultMediaConfig()
			c.Enabled = true
			return c
		},
		UpstreamBaseFunc: func(realm, product string) (string, string) {
			return srv.URL, "copilot.tencent.com"
		},
	})
	defer svc.Close()
	svc.SetCatalogCache("cn", sampleCatalog())

	// Submit video task
	req := httptest.NewRequest(http.MethodPost, "/v1/videos/generations", strings.NewReader(`{"prompt":"waves crashing","seconds":5}`))
	req = req.WithContext(WithCaller(req.Context(), CallerInfo{KeyID: "vid-key"}))
	rec := httptest.NewRecorder()
	svc.HandleVideoGenerations(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("submit status=%d body=%s", rec.Code, rec.Body.String())
	}

	var submitted PublicTask
	if err := json.Unmarshal(rec.Body.Bytes(), &submitted); err != nil {
		t.Fatal(err)
	}
	if submitted.ID == "" {
		t.Fatalf("expected non-empty task id")
	}

	// Wait for background goroutine to finish polling + download
	done := svc.Tasks().Wait(context.Background(), submitted.ID, 3*time.Second)
	if done == nil || done.Status != StatusCompleted {
		t.Fatalf("expected completed task, got %+v", done)
	}
	if done.Credit == nil || *done.Credit != 64.28 {
		t.Fatalf("expected credit 64.28, got %v", done.Credit)
	}

	// GET /v1/media/tasks/<id>
	getReq := httptest.NewRequest(http.MethodGet, "/v1/media/tasks/"+submitted.ID, nil)
	getReq = getReq.WithContext(WithCaller(getReq.Context(), CallerInfo{KeyID: "vid-key"}))
	getRec := httptest.NewRecorder()
	svc.HandleMediaTasks(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET task status=%d body=%s", getRec.Code, getRec.Body.String())
	}
	var pub PublicTask
	if err := json.Unmarshal(getRec.Body.Bytes(), &pub); err != nil {
		t.Fatal(err)
	}
	if pub.Status != "completed" || !strings.HasPrefix(pub.URL, "/v1/media/tasks/"+submitted.ID+"/content?i=0&t=") {
		t.Fatalf("unexpected public task: %+v", pub)
	}

	// GET /v1/media/tasks/<id>/content using signed token (no API key required)
	dlReq := httptest.NewRequest(http.MethodGet, pub.URL, nil)
	dlRec := httptest.NewRecorder()
	svc.HandleMediaTasks(dlRec, dlReq)
	if dlRec.Code != http.StatusOK {
		t.Fatalf("download status=%d body=%s", dlRec.Code, dlRec.Body.String())
	}
	if !bytes.Equal(dlRec.Body.Bytes(), mp4Bytes) {
		t.Fatalf("downloaded bytes mismatch")
	}

	// Cross-key isolation: another key cannot view this task (404)
	otherReq := httptest.NewRequest(http.MethodGet, "/v1/media/tasks/"+submitted.ID, nil)
	otherReq = otherReq.WithContext(WithCaller(otherReq.Context(), CallerInfo{KeyID: "other-key"}))
	otherRec := httptest.NewRecorder()
	svc.HandleMediaTasks(otherRec, otherReq)
	if otherRec.Code != http.StatusNotFound {
		t.Fatalf("other key should get 404, got %d", otherRec.Code)
	}

	// Verify JSONL persistence reloads cleanly on restart.
	svc.Close()
	reloaded := NewTaskStore(TaskStoreOptions{OutDir: outDir})
	defer reloaded.Close()
	rt := reloaded.Get(submitted.ID)
	if rt == nil || rt.Status != StatusCompleted || len(rt.Videos) != 1 {
		t.Fatalf("reloaded task mismatch: %+v", rt)
	}
}

func TestVideoTaskCancelAndConcurrencyQueue(t *testing.T) {
	var mu sync.Mutex
	var blockCh = make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case VideoGenerationsPath:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"id": "up-slow"},
			})
		case VideoTasksPath:
			mu.Lock()
			ch := blockCh
			mu.Unlock()
			select {
			case <-ch:
			case <-r.Context().Done():
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"status": "running"},
			})
		}
	}))
	defer func() {
		close(blockCh)
		srv.Close()
	}()

	pool, dir := setupTestPool(t, map[string]any{
		"uid":         "u-conc-1",
		"realm":       "cn",
		"enabled":     true,
		"accessToken": "tok-conc-1",
		"product":     "workbuddy",
	})
	svc := NewService(ServiceOptions{
		AccountsDir:  dir,
		OutDir:       filepath.Join(dir, "media"),
		Pool:         pool,
		Clients:      upstream.NewClientPool(),
		PollInterval: 20 * time.Millisecond,
		PollTimeout:  5 * time.Second,
		ConfigFunc: func() MediaConfig {
			c := DefaultMediaConfig()
			c.Enabled = true
			c.VideoConcurrency = 1
			return c
		},
		UpstreamBaseFunc: func(realm, product string) (string, string) {
			return srv.URL, "copilot.tencent.com"
		},
	})
	defer svc.Close()
	svc.SetCatalogCache("cn", sampleCatalog())

	// Task 1 occupies the single active video concurrency slot.
	req1 := httptest.NewRequest(http.MethodPost, "/v1/videos/generations", strings.NewReader(`{"prompt":"first"}`))
	req1 = req1.WithContext(WithCaller(req1.Context(), CallerInfo{KeyID: "k1"}))
	rec1 := httptest.NewRecorder()
	svc.HandleVideoGenerations(rec1, req1)
	if rec1.Code != http.StatusAccepted {
		t.Fatalf("req1 status=%d", rec1.Code)
	}
	var t1 PublicTask
	_ = json.Unmarshal(rec1.Body.Bytes(), &t1)

	// Task 2 should queue locally (status=waiting, queue_position=1).
	req2 := httptest.NewRequest(http.MethodPost, "/v1/videos/generations", strings.NewReader(`{"prompt":"second"}`))
	req2 = req2.WithContext(WithCaller(req2.Context(), CallerInfo{KeyID: "k1"}))
	rec2 := httptest.NewRecorder()
	svc.HandleVideoGenerations(rec2, req2)
	if rec2.Code != http.StatusAccepted {
		t.Fatalf("req2 status=%d", rec2.Code)
	}
	var t2 PublicTask
	_ = json.Unmarshal(rec2.Body.Bytes(), &t2)
	if t2.QueuePosition != 1 {
		t.Fatalf("expected queue_position=1, got %d", t2.QueuePosition)
	}

	// Cancel waiting task 2 via POST /v1/media/tasks/<id>/cancel.
	cReq2 := httptest.NewRequest(http.MethodPost, "/v1/media/tasks/"+t2.ID+"/cancel", nil)
	cReq2 = cReq2.WithContext(WithCaller(cReq2.Context(), CallerInfo{KeyID: "k1"}))
	cRec2 := httptest.NewRecorder()
	svc.HandleMediaTasks(cRec2, cReq2)
	if cRec2.Code != http.StatusOK {
		t.Fatalf("cancel waiting status=%d body=%s", cRec2.Code, cRec2.Body.String())
	}
	var canceled2 PublicTask
	_ = json.Unmarshal(cRec2.Body.Bytes(), &canceled2)
	if canceled2.Status != "failed" || canceled2.Error == nil || canceled2.Error.Code != "cancelled" {
		t.Fatalf("unexpected cancelled task shape: %+v", canceled2)
	}

	// Cancel running task 1 stops polling cleanly.
	cReq1 := httptest.NewRequest(http.MethodPost, "/v1/media/tasks/"+t1.ID+"/cancel", nil)
	cReq1 = cReq1.WithContext(WithCaller(cReq1.Context(), CallerInfo{KeyID: "k1"}))
	cRec1 := httptest.NewRecorder()
	svc.HandleMediaTasks(cRec1, cReq1)
	if cRec1.Code != http.StatusOK {
		t.Fatalf("cancel running status=%d body=%s", cRec1.Code, cRec1.Body.String())
	}

	// Cancelling an already cancelled task returns 409 Conflict.
	cReqAgain := httptest.NewRequest(http.MethodPost, "/v1/media/tasks/"+t1.ID+"/cancel", nil)
	cReqAgain = cReqAgain.WithContext(WithCaller(cReqAgain.Context(), CallerInfo{KeyID: "k1"}))
	cRecAgain := httptest.NewRecorder()
	svc.HandleMediaTasks(cRecAgain, cReqAgain)
	if cRecAgain.Code != http.StatusConflict {
		t.Fatalf("re-cancel expected 409, got %d", cRecAgain.Code)
	}

	// List tasks via GET /v1/media/tasks
	listReq := httptest.NewRequest(http.MethodGet, "/v1/media/tasks", nil)
	listReq = listReq.WithContext(WithCaller(listReq.Context(), CallerInfo{KeyID: "k1"}))
	listRec := httptest.NewRecorder()
	svc.HandleMediaTasks(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("list status=%d", listRec.Code)
	}
	var listResp map[string]any
	_ = json.Unmarshal(listRec.Body.Bytes(), &listResp)
	tasksList, _ := listResp["tasks"].([]any)
	if len(tasksList) != 2 {
		t.Fatalf("expected 2 tasks in list, got %d", len(tasksList))
	}
}
