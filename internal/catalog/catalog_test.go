package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestStaticCatalogPortParity(t *testing.T) {
	if len(StaticIntlModels) != 23 {
		t.Fatalf("StaticIntlModels len = %d, want 23", len(StaticIntlModels))
	}
	if len(StaticCNModels) != 39 {
		t.Fatalf("StaticCNModels len = %d, want 39", len(StaticCNModels))
	}

	mgr := NewManager(t.TempDir())

	intl := mgr.ModelsForRealm("intl")
	if len(intl) == 0 {
		t.Fatalf("expected non-empty intl static catalog")
	}
	seenIntl := map[string]map[string]any{}
	for _, m := range intl {
		id := m["id"].(string)
		seenIntl[id] = m
		if m["source"] != "static" {
			t.Fatalf("model %s source = %v, want static", id, m["source"])
		}
		if m["object"] != "model" || m["owned_by"] != "workbuddy" {
			t.Fatalf("unexpected OpenAI fields for %s: %+v", id, m)
		}
	}
	// Virtual aliases must be excluded
	for _, excluded := range []string{"default-model", "fast-model", "balanced-model", "primary-model"} {
		if _, exists := seenIntl[excluded]; exists {
			t.Fatalf("virtual alias %s must not appear in ModelsForRealm", excluded)
		}
	}
	// Issue #315: glm-5.3-flash forces vision=false and adds vision_note
	flash := seenIntl["glm-5.3-flash"]
	if flash == nil {
		t.Fatalf("glm-5.3-flash missing from intl catalog")
	}
	if flash["supports_vision"] != false || flash["vision"] != false || flash["vision_note"] == nil {
		t.Fatalf("glm-5.3-flash vision override broken: %+v", flash)
	}

	// CN catalog should have hy4-preview-f first per CNUIOrder
	cn := mgr.ModelsForRealm("cn")
	if len(cn) == 0 {
		t.Fatalf("expected non-empty cn static catalog")
	}
	if cn[0]["id"] != "hy4-preview-f" {
		t.Fatalf("cn[0] = %v, want hy4-preview-f", cn[0]["id"])
	}
	if cn[0]["credits"] != "x0.00" {
		t.Fatalf("hy4-preview-f credits = %v, want x0.00", cn[0]["credits"])
	}
}

func TestRefreshFromUpstreamMergeAndTiers(t *testing.T) {
	mgr := NewManager(t.TempDir())
	fixedNow := time.Date(2026, 11, 19, 10, 0, 0, 0, time.UTC)
	mgr.nowFn = func() time.Time { return fixedNow }

	livePayload := `{
		"data": {
			"agents": [
				{
					"name": "cli",
					"models": [
						"default-model",
						"deepseek-v4.1-flash",
						"deepseek-v4.1-flash-sg",
						"gpt-6-astra",
						"brand-new-model-2026",
						"unpriced-internal-model"
					]
				}
			],
			"models": [
				{
					"id": "deepseek-v4.1-flash",
					"name": "DeepSeek V4.1 Live",
					"credits": "x0.05",
					"reasoning": {"effort": "high"}
				},
				{
					"id": "gpt-6-astra",
					"credits": "x5.00"
				},
				{
					"id": "brand-new-model-2026",
					"name": "Brand New 2026",
					"credits": "x0.42",
					"maxInputTokens": 500000,
					"maxOutputTokens": 64000,
					"supportsImages": true,
					"supportsToolCall": true,
					"supportsReasoning": true,
					"vendor": "z"
				},
				{
					"id": "unpriced-internal-model",
					"name": "Unpriced",
					"credits": ""
				}
			],
			"modelTiers": [
				{
					"enabled": true,
					"requiredUserType": "standard",
					"modelIds": ["gpt-6-astra"]
				},
				{
					"enabled": true,
					"requiredUserType": "standard",
					"badge": {"label": "订阅优先"},
					"modelIds": ["deepseek-v4.1-flash"]
				}
			]
		}
	}`

	count, err := mgr.RefreshFromUpstream(
		context.Background(),
		"intl",
		"https://www.workbuddy.ai/v3/config",
		func(ctx context.Context, url string) ([]byte, error) {
			if url != "https://www.workbuddy.ai/v3/config" {
				return nil, errors.New("unexpected url")
			}
			return []byte(livePayload), nil
		},
	)
	if err != nil {
		t.Fatalf("RefreshFromUpstream failed: %v", err)
	}
	if count == 0 {
		t.Fatalf("expected count > 0")
	}

	models := mgr.ModelsForRealm("intl")
	byID := map[string]map[string]any{}
	for _, m := range models {
		byID[m["id"].(string)] = m
	}

	// Live override applied + reasoning.supportedEfforts preserved from static merge!
	ds := byID["deepseek-v4.1-flash"]
	if ds == nil {
		t.Fatalf("deepseek-v4.1-flash missing")
	}
	if ds["source"] != "remote" || ds["credits"] != "x0.05" || ds["name"] != "DeepSeek V4.1 Live" {
		t.Fatalf("live metadata not merged: %+v", ds)
	}
	if ds["reasoning_efforts"] == nil {
		t.Fatalf("expected static supportedEfforts preserved during mergeReasoning: %+v", ds)
	}
	// Priority-only badge must NOT mark deepseek-v4.1-flash as PRO-only entitlement
	if _, hasEnt := ds["entitlement"]; hasEnt {
		t.Fatalf("订阅优先 model must not be marked PRO-only: %+v", ds["entitlement"])
	}

	// Exclusive PRO tier must set entitlement
	gpt6 := byID["gpt-6-astra"]
	if gpt6 == nil || gpt6["entitlement"] == nil {
		t.Fatalf("expected PRO entitlement on gpt-6-astra: %+v", gpt6)
	}

	// Brand new priced model from live /v3/config must be included; unpriced excluded
	if byID["brand-new-model-2026"] == nil {
		t.Fatalf("expected brand-new-model-2026 in live catalog")
	}
	if byID["unpriced-internal-model"] != nil {
		t.Fatalf("unpriced model must be hidden")
	}

	// Failing refresh must NOT clobber existing live cache
	if _, err := mgr.RefreshFromUpstream(context.Background(), "intl", "https://www.workbuddy.ai/v3/config",
		func(ctx context.Context, url string) ([]byte, error) {
			return []byte(`{"data":{"agents":[]}}`), nil
		}); err == nil {
		t.Fatalf("expected error on empty live list")
	}
	afterFail := mgr.ModelsForRealm("intl")
	if len(afterFail) != len(models) || afterFail[0]["source"] != "remote" {
		t.Fatalf("failed refresh corrupted previous cache")
	}
}

func TestHandleV1ModelsMetadataAndKeyFilter(t *testing.T) {
	mgr := NewManager(t.TempDir())
	fixedNow := time.Date(2026, 11, 19, 10, 30, 0, 0, time.UTC)
	mgr.nowFn = func() time.Time { return fixedNow }

	// 1. Static fallback response structure
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/models?realm=cn", nil)
	mgr.HandleV1Models(rec, req, "", nil, false)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var resp struct {
		Object    string           `json:"object"`
		Data      []map[string]any `json:"data"`
		Realm     string           `json:"realm"`
		Source    string           `json:"source"`
		UpdatedAt int64            `json:"updated_at"`
		Catalog   map[string]any   `json:"catalog"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.Object != "list" || resp.Realm != "cn" || resp.Source != "static" || len(resp.Data) == 0 {
		t.Fatalf("unexpected static /v1/models response: object=%s realm=%s source=%s len=%d",
			resp.Object, resp.Realm, resp.Source, len(resp.Data))
	}
	if resp.Catalog["source"] != "bundled" {
		t.Fatalf("expected dashboard.html catalog.source=bundled, got %v", resp.Catalog["source"])
	}

	// 2. Key allowlist filtering (supports glob patterns like glm-*)
	recFiltered := httptest.NewRecorder()
	reqFiltered := httptest.NewRequest(http.MethodGet, "/v1/models?realm=cn", nil)
	mgr.HandleV1Models(recFiltered, reqFiltered, "cn", []string{"glm-5.3*", "hy3"}, true)
	var filteredResp struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(recFiltered.Body.Bytes(), &filteredResp); err != nil {
		t.Fatal(err)
	}
	if len(filteredResp.Data) != 3 {
		t.Fatalf("expected 3 filtered models (hy3, glm-5.3, glm-5.3-flash), got %d: %+v",
			len(filteredResp.Data), filteredResp.Data)
	}

	// 3. filterByKey=false ignores keyAllowedModels
	recUnfiltered := httptest.NewRecorder()
	mgr.HandleV1Models(recUnfiltered, reqFiltered, "cn", []string{"hy3"}, false)
	var unfilteredResp struct {
		Data []map[string]any `json:"data"`
	}
	_ = json.Unmarshal(recUnfiltered.Body.Bytes(), &unfilteredResp)
	if len(unfilteredResp.Data) <= 3 {
		t.Fatalf("filterByKey=false should return full catalog, got %d", len(unfilteredResp.Data))
	}
}
