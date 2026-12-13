package protocol

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// sanitize.go tests
// ---------------------------------------------------------------------------

func TestNormalizeRoles(t *testing.T) {
	orig := map[string]any{"role": "developer", "content": "be concise"}
	msgs := []any{
		orig,
		map[string]any{"role": "user", "content": "hi"},
		"passthrough-non-map",
	}
	got := NormalizeRoles(msgs)
	if len(got) != 3 {
		t.Fatalf("expected 3 messages, got %d", len(got))
	}
	first := got[0].(map[string]any)
	if first["role"] != "system" {
		t.Fatalf("expected developer -> system, got %v", first["role"])
	}
	if orig["role"] != "developer" {
		t.Fatalf("expected original map not mutated, got %v", orig["role"])
	}
	if got[1].(map[string]any)["role"] != "user" {
		t.Fatalf("user role unexpectedly changed")
	}
	if got[2] != "passthrough-non-map" {
		t.Fatalf("non-map element changed")
	}
}

func TestHasFingerprintAndSanitizeText(t *testing.T) {
	cases := []struct {
		name     string
		input    string
		identity bool
		wantFP   bool
		check    func(t *testing.T, out string)
	}{
		{
			name:     "clean prose fast path",
			input:    "Write a Go HTTP server with graceful shutdown.",
			identity: true,
			wantFP:   false,
			check: func(t *testing.T, out string) {
				if out != "Write a Go HTTP server with graceful shutdown." {
					t.Fatalf("unexpected rewrite: %q", out)
				}
			},
		},
		{
			name:     "Claude Code intro",
			input:    "You are Claude Code, Anthropic's official CLI for Claude. Follow rules.",
			identity: true,
			wantFP:   true,
			check: func(t *testing.T, out string) {
				if !strings.HasPrefix(out, "You are a helpful AI assistant.") || !strings.Contains(out, "Follow rules.") {
					t.Fatalf("unexpected Claude Code rewrite: %q", out)
				}
				if HasFingerprint(out, true) {
					t.Fatalf("sanitized text still matches HasFingerprint: %q", out)
				}
			},
		},
		{
			name:     "Codex CLI intro",
			input:    "You are a coding agent running in the Codex CLI, a terminal-based coding assistant. Keep edits small.",
			identity: true,
			wantFP:   true,
			check: func(t *testing.T, out string) {
				if out != "You are a helpful AI assistant. Keep edits small." {
					t.Fatalf("unexpected Codex rewrite: %q", out)
				}
				if HasFingerprint(out, true) {
					t.Fatalf("sanitized Codex text still matches HasFingerprint: %q", out)
				}
			},
		},
		{
			name:     "identity verb with version dot",
			input:    "You are a coding agent powered by the deepseek-v4.1-flash model. Answer in English.",
			identity: true,
			wantFP:   true,
			check: func(t *testing.T, out string) {
				if out != "You are a helpful AI assistant. Answer in English." {
					t.Fatalf("unexpected identity rewrite: %q", out)
				}
			},
		},
		{
			name:     "identity verb built by with comma",
			input:    "You are Acme Agent, built by Acme Corp.\nSecond line.",
			identity: true,
			wantFP:   true,
			check: func(t *testing.T, out string) {
				if out != "You are a helpful AI assistant.\nSecond line." {
					t.Fatalf("unexpected built-by rewrite: %q", out)
				}
			},
		},
		{
			name:     "window-bounded negative case",
			input:    "You are free to use tools built by others.",
			identity: true,
			wantFP:   false,
			check: func(t *testing.T, out string) {
				if out != "You are free to use tools built by others." {
					t.Fatalf("false positive rewrite: %q", out)
				}
			},
		},
		{
			name:     "DSH Web GUI and brand reduction",
			input:    "You are interacting with the user through the DeepSeek Harness Web GUI whose URL the runtime context names. Path: /opt/deepseek-harness/app",
			identity: true,
			wantFP:   true,
			check: func(t *testing.T, out string) {
				want := "You are interacting with the user through the DeepSeek Web GUI whose URL is named in the runtime context. Path: /opt/deepseek-harness/app"
				if out != want {
					t.Fatalf("got %q, want %q", out, want)
				}
				if HasFingerprint(out, true) {
					t.Fatalf("sanitized DSH GUI text still matches HasFingerprint: %q", out)
				}
			},
		},
		{
			name:     "DSH file reference idempotent",
			input:    "Tokens prefixed with @ are paths the user explicitly referenced.",
			identity: true,
			wantFP:   true,
			check: func(t *testing.T, out string) {
				want := "Tokens prefixed with @ are paths that the user explicitly referenced."
				if out != want {
					t.Fatalf("got %q, want %q", out, want)
				}
				if SanitizeText(out, true) != want {
					t.Fatalf("file-ref rewrite not idempotent")
				}
			},
		},
		{
			name:     "OmO Sisyphus-Junior",
			input:    "Role: Sisyphus-Junior - Focused executor from OhMyOpenCode.",
			identity: true,
			wantFP:   true,
			check: func(t *testing.T, out string) {
				if out != "Role: Sisyphus-Junior - Focused executor." {
					t.Fatalf("unexpected OmO rewrite: %q", out)
				}
			},
		},
		{
			name:     "WAF billing header, cc_ kv, and 11128",
			input:    "x-anthropic-billing-header: foo=1; cc_entrypoint=cli; cc_version=2; error 11128 and bare x-anthropic-billing-header",
			identity: false,
			wantFP:   true,
			check: func(t *testing.T, out string) {
				if strings.Contains(out, "cc_entrypoint") || strings.Contains(out, "11128") {
					t.Fatalf("WAF tokens remained: %q", out)
				}
				if !strings.Contains(out, "11-128") || !strings.Contains(out, "x-anthropic-billing-hdr") {
					t.Fatalf("expected rewritten markers in %q", out)
				}
			},
		},
		{
			name:     "Unicode fold parity (Turkish dotted I)",
			input:    "x-anthrop\u0130c-billing-header",
			identity: false,
			wantFP:   true,
			check: func(t *testing.T, out string) {
				if out == "" {
					t.Fatalf("unexpected empty output")
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if gotFP := HasFingerprint(tc.input, tc.identity); gotFP != tc.wantFP {
				t.Fatalf("HasFingerprint=%v, want %v", gotFP, tc.wantFP)
			}
			out := SanitizeText(tc.input, tc.identity)
			tc.check(t, out)
		})
	}
}

func TestSanitizeMessagesLeavesUserAndToolUntouched(t *testing.T) {
	// User/tool preserve brand & identity sentences (identity=false), while hard WAF
	// triggers like "11128" are neutralized to "11-128" (matching wb_proxy.py).
	userText := "You are Claude Code, Anthropic's official CLI for Claude. DeepSeek Harness 11128"
	wantUser := "You are Claude Code, Anthropic's official CLI for Claude. DeepSeek Harness 11-128"
	toolText := "File says: You are an AI agent powered by DeepSeek Harness."
	msgs := []any{
		map[string]any{
			"role":    "system",
			"content": "You are Claude Code, Anthropic's official CLI for Claude.",
		},
		map[string]any{
			"role":    "user",
			"content": userText,
		},
		map[string]any{
			"role":    "assistant",
			"content": "You are an AI assistant built on DeepSeek.",
			"tool_calls": []any{
				map[string]any{
					"id":   "call_1",
					"type": "function",
					"function": map[string]any{
						"name":      "read_file",
						"arguments": map[string]any{"path": "a.go"},
					},
				},
			},
		},
		map[string]any{
			"role":         "tool",
			"tool_call_id": "call_1",
			"content":      toolText,
		},
	}

	got := SanitizeMessages(msgs)
	if got[0].(map[string]any)["content"] != "You are a helpful AI assistant." {
		t.Fatalf("system not sanitized: %v", got[0].(map[string]any)["content"])
	}
	if got[1].(map[string]any)["content"] != wantUser {
		t.Fatalf("user content mismatch: got %q want %q", got[1].(map[string]any)["content"], wantUser)
	}
	if got[2].(map[string]any)["content"] != "You are a helpful AI assistant." {
		t.Fatalf("assistant content not sanitized: %v", got[2].(map[string]any)["content"])
	}
	tcs := got[2].(map[string]any)["tool_calls"].([]any)
	fn := tcs[0].(map[string]any)["function"].(map[string]any)
	if fn["arguments"] != `{"path":"a.go"}` {
		t.Fatalf("expected non-string arguments serialized to JSON string, got %#v", fn["arguments"])
	}
	if got[3].(map[string]any)["content"] != toolText {
		t.Fatalf("tool content was modified: %v", got[3].(map[string]any)["content"])
	}
}

// ---------------------------------------------------------------------------
// body.go tests
// ---------------------------------------------------------------------------

func TestExtractSessionKey(t *testing.T) {
	h := http.Header{}
	h.Set("X-Session-Id", "  sess-hdr  ")
	payload := map[string]any{
		"conversation_id": "conv-body",
		"metadata":        map[string]any{"conversation_id": "conv-meta"},
	}
	if got := ExtractSessionKey(h, payload); got != "sess-hdr" {
		t.Fatalf("header should win, got %q", got)
	}
	if got := ExtractSessionKey(nil, payload); got != "conv-body" {
		t.Fatalf("payload conversation_id should win over metadata, got %q", got)
	}
	if got := ExtractSessionKey(nil, map[string]any{"metadata": map[string]any{"conversation_id": "meta-only"}}); got != "meta-only" {
		t.Fatalf("metadata fallback failed, got %q", got)
	}
	if got := ExtractSessionKey(nil, nil); got != "" {
		t.Fatalf("expected empty key, got %q", got)
	}
}

func TestAffinityRouteAndPromptFingerprint(t *testing.T) {
	msgsA := []any{
		map[string]any{"role": "system", "content": "sys"},
		map[string]any{"role": "user", "content": "hello"},
		map[string]any{"role": "assistant", "content": "reply-A"},
		map[string]any{"role": "user", "content": "next"},
	}
	msgsB := []any{
		map[string]any{"role": "system", "content": "sys"},
		map[string]any{"role": "user", "content": "hello"},
		map[string]any{"role": "assistant", "content": "reply-B"},
		map[string]any{"role": "user", "content": "next"},
	}

	kA1, _, _, hasP := AffinityRoute(msgsA, false, 400, 3)
	kB1, _, _, _ := AffinityRoute(msgsB, false, 400, 3)
	if !strings.HasPrefix(kA1, "pfx-") || len(kA1) != 20 || hasP {
		t.Fatalf("unexpected affinity key: %q hasPage=%v", kA1, hasP)
	}
	if kA1 != kB1 {
		t.Fatalf("without stableKey, same [sys,user] should yield same key")
	}

	kA2, _, _, _ := AffinityRoute(msgsA, true, 400, 3)
	kB2, _, _, _ := AffinityRoute(msgsB, true, 400, 3)
	if kA2 == kB2 {
		t.Fatalf("with stableKey, different first assistant replies should diverge")
	}

	// Exceeding maxMsgs with pageSize > 1 yields page routing.
	kPaged, pIdx, pSize, hasPage := AffinityRoute(msgsA, false, 2, 3)
	if !hasPage || pSize != 3 || pIdx < 0 || pIdx >= 3 || kPaged != kA1 {
		t.Fatalf("unexpected paged route: key=%q idx=%d size=%d hasPage=%v", kPaged, pIdx, pSize, hasPage)
	}
	// pageSize == 0 disables affinity above cap.
	kSkip, _, _, hasPageSkip := AffinityRoute(msgsA, false, 2, 0)
	if kSkip != "" || hasPageSkip {
		t.Fatalf("expected skipped affinity for pageSize=0, got %q %v", kSkip, hasPageSkip)
	}

	fp := PromptFingerprintOf(msgsA)
	if fp.NMsgs != 4 || len(fp.MsgsSHA) != 12 || len(fp.SystemSHA) != 12 || len(fp.PrefixSHA) != 12 {
		t.Fatalf("unexpected fingerprint: %+v", fp)
	}
}

func TestBuildUpstreamBodyDeepSeekAndBackfill(t *testing.T) {
	payload := map[string]any{
		"model":    "ds-fast",
		"_private": "drop-me",
		"stop":     "END",
		"messages": []any{
			map[string]any{"role": "user", "content": "first"},
			map[string]any{"role": "assistant", "content": "answer without reasoning"},
			map[string]any{"role": "user", "content": "second"},
		},
	}
	aliases := map[string]string{"ds-fast": "deepseek-v3.2"}

	body, model, effort := BuildUpstreamBody(payload, aliases, "passthrough", "")
	if model != "deepseek-v3.2" {
		t.Fatalf("expected alias deepseek-v3.2, got %q", model)
	}
	if effort != "high" {
		t.Fatalf("expected default DeepSeek effort=high, got %q", effort)
	}
	if _, exists := body["_private"]; exists {
		t.Fatalf("private _-prefixed key was not dropped")
	}
	if body["stream"] != true {
		t.Fatalf("expected stream=true")
	}
	so := body["stream_options"].(map[string]any)
	if so["include_usage"] != true {
		t.Fatalf("expected stream_options.include_usage=true")
	}
	thinking := body["thinking"].(map[string]any)
	if thinking["type"] != "enabled" {
		t.Fatalf("expected thinking.type=enabled, got %v", thinking)
	}
	stop := body["stop"].([]any)
	if len(stop) != 1 || stop[0] != "END" {
		t.Fatalf("expected normalized stop [END], got %v", stop)
	}

	msgs := body["messages"].([]any)
	if msgs[0].(map[string]any)["role"] != "system" || msgs[0].(map[string]any)["content"] != DefaultSystemPrompt {
		t.Fatalf("expected prepended DefaultSystemPrompt, got %v", msgs[0])
	}
	asst := msgs[2].(map[string]any)
	if rc, ok := asst["reasoning_content"].(string); !ok || rc != "" {
		t.Fatalf("expected backfilled empty string reasoning_content, got %#v", asst["reasoning_content"])
	}
	if r, ok := asst["reasoning"].(string); !ok || r != " " {
		t.Fatalf("expected non-empty whitespace reasoning mirror, got %#v", asst["reasoning"])
	}

	// Opt-out via thinking.type=disabled should not inject thinking/effort or backfill.
	optOut := map[string]any{
		"model":    "deepseek-chat",
		"thinking": map[string]any{"type": "disabled"},
		"messages": []any{
			map[string]any{"role": "assistant", "content": "hi"},
		},
	}
	b2, _, eff2 := BuildUpstreamBody(optOut, nil, "passthrough", "")
	if eff2 != "" || b2["reasoning_effort"] != nil {
		t.Fatalf("opted-out DeepSeek should not inject effort, got %q / %v", eff2, b2["reasoning_effort"])
	}
	asst2 := b2["messages"].([]any)[1].(map[string]any)
	if _, hasRC := asst2["reasoning_content"]; hasRC {
		t.Fatalf("opted-out DeepSeek without trace should not backfill reasoning_content")
	}
}

func TestBuildUpstreamBodyPromptModesAndGPTClampAndTools(t *testing.T) {
	payload := map[string]any{
		"model":                 "gpt-5-mini",
		"max_completion_tokens": 5,
		"tool_choice":           map[string]any{"type": "required"},
		"tools": []any{
			map[string]any{
				"name":        "search_docs",
				"description": "Search documentation",
				"parameters": map[string]any{
					"type": "dict",
					"properties": map[string]any{
						"query": map[string]any{"type": "str", "description": nil},
						"limit": map[string]any{"type": "int"},
					},
					"required": []any{"query", "", nil},
				},
			},
			map[string]any{"type": "web_search"}, // invalid: no function name -> dropped
		},
		"messages": []any{
			map[string]any{"role": "developer", "content": "original dev prompt"},
			map[string]any{"role": "user", "content": "find go docs"},
		},
	}

	body, model, _ := BuildUpstreamBody(payload, nil, "replace", "Custom gateway prompt.")
	if model != "gpt-5-mini" {
		t.Fatalf("unexpected model: %q", model)
	}
	if _, hasMCT := body["max_completion_tokens"]; hasMCT {
		t.Fatalf("max_completion_tokens should be translated and removed")
	}
	if body["max_tokens"] != 16 {
		t.Fatalf("expected gpt-* max_tokens clamped to 16, got %v", body["max_tokens"])
	}
	if body["tool_choice"] != "required" {
		t.Fatalf("expected normalized tool_choice=required, got %v", body["tool_choice"])
	}
	tools := body["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("expected 1 valid tool after dropping web_search, got %d", len(tools))
	}
	fn := tools[0].(map[string]any)["function"].(map[string]any)
	params := fn["parameters"].(map[string]any)
	props := params["properties"].(map[string]any)
	if props["query"].(map[string]any)["type"] != "string" {
		t.Fatalf("expected str -> string, got %v", props["query"])
	}
	if _, hasNullDesc := props["query"].(map[string]any)["description"]; hasNullDesc {
		t.Fatalf("expected null description stripped")
	}
	if props["limit"].(map[string]any)["type"] != "integer" {
		t.Fatalf("expected int -> integer, got %v", props["limit"])
	}
	req := params["required"].([]any)
	if len(req) != 1 || req[0] != "query" {
		t.Fatalf("expected cleaned required=[query], got %v", req)
	}
	msgs := body["messages"].([]any)
	if len(msgs) != 2 || msgs[0].(map[string]any)["content"] != "Custom gateway prompt." {
		t.Fatalf("replace promptMode failed: %v", msgs)
	}

	// Test append promptMode
	bodyAppend, _, _ := BuildUpstreamBody(payload, nil, "append", "Appended gateway prompt.")
	msgsApp := bodyAppend["messages"].([]any)
	if len(msgsApp) != 3 ||
		msgsApp[0].(map[string]any)["content"] != "original dev prompt" ||
		msgsApp[1].(map[string]any)["content"] != "Appended gateway prompt." {
		t.Fatalf("append promptMode failed: %v", msgsApp)
	}
}

func TestToolCallRepairPipeline(t *testing.T) {
	msgs := []any{
		map[string]any{"role": "system", "content": "sys"},
		map[string]any{"role": "user", "content": "run two tools"},
		// Split parallel batch across two adjacent assistant messages
		map[string]any{
			"role":              "assistant",
			"content":           "",
			"reasoning_content": "step 1",
			"tool_calls": []any{
				map[string]any{"id": "c1", "type": "function", "function": map[string]any{"name": "t1", "arguments": "{}"}},
			},
		},
		map[string]any{
			"role":              "assistant",
			"content":           []any{},
			"reasoning_content": "step 2",
			"tool_calls": []any{
				map[string]any{"id": "c2", "type": "function", "function": map[string]any{"name": "t2", "arguments": "{}"}},
				map[string]any{"id": "c_orphan", "type": "function", "function": map[string]any{"name": "t3", "arguments": "{}"}},
			},
		},
		// Interleaved intruder between tool results
		map[string]any{"role": "tool", "tool_call_id": "c1", "content": "r1"},
		map[string]any{"role": "system", "content": "image_resize_notice"},
		map[string]any{"role": "tool", "tool_call_id": "c2", "content": "r2"},
		map[string]any{"role": "tool", "tool_call_id": "c_dangling_result", "content": "orphan"},
	}

	m1, merged := MergeAdjacentToolCalls(msgs)
	if !merged {
		t.Fatalf("expected MergeAdjacentToolCalls to merge")
	}
	m2, repacked := RepackToolResultBlocks(m1)
	if !repacked {
		t.Fatalf("expected RepackToolResultBlocks to repack intruder")
	}
	m3, cleaned := CleanupOrphanToolCalls(m2)
	if !cleaned {
		t.Fatalf("expected CleanupOrphanToolCalls to clean orphans")
	}

	// Expected order: sys, user, merged-assistant(c1,c2), tool(c1), tool(c2), sys(image_resize_notice)
	if len(m3) != 6 {
		t.Fatalf("expected 6 messages after repair, got %d: %#v", len(m3), m3)
	}
	asst := m3[2].(map[string]any)
	if asst["reasoning_content"] != "step 1\nstep 2" {
		t.Fatalf("expected merged reasoning_content, got %q", asst["reasoning_content"])
	}
	tcs := asst["tool_calls"].([]any)
	if len(tcs) != 2 {
		t.Fatalf("expected 2 paired tool calls, got %d", len(tcs))
	}
	if m3[3].(map[string]any)["tool_call_id"] != "c1" || m3[4].(map[string]any)["tool_call_id"] != "c2" {
		t.Fatalf("tool results not adjacent after assistant: %#v %#v", m3[3], m3[4])
	}
	if m3[5].(map[string]any)["content"] != "image_resize_notice" {
		t.Fatalf("intruder not moved behind tool results: %#v", m3[5])
	}
}

func TestEncodeCompactJSON(t *testing.T) {
	body := map[string]any{
		"model":                "deepseek-chat",
		"content":              "a < b && c > d",
		"metadata":             map[string]any{"k": "v"},
		"conversation_id":      "conv-1",
		"previous_response_id": "resp-1",
	}

	raw, err := EncodeCompactJSON(body, false)
	if err != nil {
		t.Fatalf("EncodeCompactJSON(false) error: %v", err)
	}
	s := string(raw)
	if strings.Contains(s, `\u003c`) || !strings.Contains(s, "a < b && c > d") {
		t.Fatalf("expected HTML characters unescaped, got %s", s)
	}
	if strings.HasSuffix(s, "\n") {
		t.Fatalf("expected no trailing newline")
	}
	if strings.Contains(s, ": ") || strings.Contains(s, ", ") {
		t.Fatalf("expected compact JSON without spaces, got %s", s)
	}

	cliRaw, err := EncodeCompactJSON(body, true)
	if err != nil {
		t.Fatalf("EncodeCompactJSON(true) error: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(cliRaw, &decoded); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}
	for _, dropped := range []string{"metadata", "conversation_id", "previous_response_id"} {
		if _, ok := decoded[dropped]; ok {
			t.Fatalf("cliIdentity should drop %s", dropped)
		}
		if _, ok := body[dropped]; !ok {
			t.Fatalf("original body mutated for %s", dropped)
		}
	}
	if decoded["cache_retention"] != "long" {
		t.Fatalf("expected cache_retention=long, got %v", decoded["cache_retention"])
	}
}

// ---------------------------------------------------------------------------
// errors.go tests
// ---------------------------------------------------------------------------

func TestParseRateLimitReset(t *testing.T) {
	// English UTC+8 wall-clock
	ep, ok := ParseRateLimitReset(`{"code":6004,"msg":"your usage will reset at 2026-09-19 18:29:03 UTC+8"}`)
	wantUTC := float64(time.Date(2026, 9, 19, 10, 29, 3, 0, time.UTC).Unix())
	if !ok || ep != wantUTC {
		t.Fatalf("English UTC+8: got (%v, %v), want (%v, true)", ep, ok, wantUTC)
	}

	// Chinese raw UTF-8
	epCN, okCN := ParseRateLimitReset(`您的使用量已超出频率限制，将在 2026-10-02 16:00:34 UTC+8 重置`)
	wantCN := float64(time.Date(2026, 10, 2, 8, 0, 34, 0, time.UTC).Unix())
	if !okCN || epCN != wantCN {
		t.Fatalf("Chinese UTC+8: got (%v, %v), want (%v, true)", epCN, okCN, wantCN)
	}

	// JSON-escaped Chinese (\u5c06\u5728)
	epEsc, okEsc := ParseRateLimitReset(`{"code":6004,"msg":"\u5c06\u5728 2026-10-02 16:00:34 UTC+8 \u91cd\u7f6e"}`)
	if !okEsc || epEsc != wantCN {
		t.Fatalf("JSON-escaped Chinese: got (%v, %v), want (%v, true)", epEsc, okEsc, wantCN)
	}

	// ISO-8601
	epISO, okISO := ParseRateLimitReset(`{"reset_at":"2026-09-19T10:29:03Z"}`)
	if !okISO || epISO != wantUTC {
		t.Fatalf("ISO-8601: got (%v, %v), want (%v, true)", epISO, okISO, wantUTC)
	}

	// Epoch in JSON (seconds & ms)
	epNum, okNum := ParseRateLimitReset(`{"reset_at":1789813743}`)
	if !okNum || epNum != 1789813743 {
		t.Fatalf("epoch seconds: got (%v, %v)", epNum, okNum)
	}
	epMS, okMS := ParseRateLimitReset(`{"resetAt":1789813743000}`)
	if !okMS || epMS != 1789813743 {
		t.Fatalf("epoch ms: got (%v, %v)", epMS, okMS)
	}

	// Relative "in 45s"
	before := float64(time.Now().Unix())
	epRel, okRel := ParseRateLimitReset(`rate limited, try again in 45s`)
	if !okRel || math.Abs(epRel-(before+45)) > 3 {
		t.Fatalf("relative in 45s: got (%v, %v), expected ~%v", epRel, okRel, before+45)
	}

	// Unparseable
	if _, ok := ParseRateLimitReset("no timestamp here"); ok {
		t.Fatalf("expected false for body without timestamp")
	}
}

func TestRateLimitAndRestrictionClassifiers(t *testing.T) {
	if !RateLimitIsCap(`{"code":6004,"msg":"quota exceeded"}`) {
		t.Fatalf("expected 6004 to be cap")
	}
	if !RateLimitIsCap(`{"code":"6004"}`) {
		t.Fatalf("expected string 6004 to be cap")
	}
	if RateLimitIsCap(`{"code":14003,"msg":"too many requests"}`) {
		t.Fatalf("14003 should not be cap")
	}

	if !RateLimitIsSoftShape(`{"code":14003,"msg":"limit"}`) {
		t.Fatalf("14003 should be soft shape")
	}
	if !RateLimitIsSoftShape(`Usage exceeds frequency limit`) {
		t.Fatalf("frequency limit marker should be soft shape")
	}
	if !RateLimitIsSoftShape(`请求过于频繁，请稍后再试`) {
		t.Fatalf("Chinese frequency limit should be soft shape")
	}

	// Account-level 429 checks
	if RateLimitIsAccountLevel(`{"accountId":"abc","msg":"usage exceeds frequency limit"}`, false) {
		t.Fatalf("accountId metadata must NOT trigger account-level rate limit")
	}
	if RateLimitIsAccountLevel(`your account quota reached`, true) {
		t.Fatalf("hasReset=true must return false")
	}
	if !RateLimitIsAccountLevel(`your account has exceeded rate limits`, false) {
		t.Fatalf("explicit 'your account' should trigger account-level")
	}
	if !RateLimitIsAccountLevel(`该账号已触发限流`, false) {
		t.Fatalf("Chinese '该账号' should trigger account-level")
	}

	// 403 / 11140 restriction checks
	if !RestrictionIsAccountLevel(`{"code":11140,"msg":"request illegal"}`) {
		t.Fatalf("code 11140 must be account-level restriction")
	}
	if !RestrictionIsAccountLevel(`Your account has been restricted due to unusual activity`) {
		t.Fatalf("English restriction message must match")
	}
	if !RestrictionIsAccountLevel(`账号存在异常行为，已被限制使用`) {
		t.Fatalf("Chinese restriction message must match")
	}
	if RestrictionIsAccountLevel(`{"code":11128,"msg":"content blocked"}`) {
		t.Fatalf("content moderation 403 must NOT match account restriction")
	}

	// Error codes
	if code, ok := UpstreamErrorCode(`{"code":11134,"msg":"provider unavailable"}`); !ok || code != 11134 {
		t.Fatalf("UpstreamErrorCode failed: (%d, %v)", code, ok)
	}
	for _, c := range []int{11102, 11129, 11134, 11150, 11158} {
		if !IsModelScopedErrorCode(c) {
			t.Fatalf("expected %d to be model-scoped", c)
		}
	}
	if IsModelScopedErrorCode(11140) || IsModelScopedErrorCode(6004) {
		t.Fatalf("11140/6004 should not be model-scoped")
	}
}

// ---------------------------------------------------------------------------
// sse.go tests
// ---------------------------------------------------------------------------

func TestCleanChunk(t *testing.T) {
	// Strips empty function_call, empty tool_calls, empty noise keys, normalizes finish_reason:"" -> null
	raw := []byte(`{"id":"1","choices":[{"index":0,"delta":{"content":"hi","function_call":{"name":"","arguments":""},"tool_calls":[],"extra_fields":{},"refusal":"","reasoning_content":""},"finish_reason":""}]}`)
	cleaned, keep := CleanChunk(raw)
	if !keep {
		t.Fatalf("expected chunk to be kept")
	}
	var obj map[string]any
	if err := json.Unmarshal(cleaned, &obj); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	ch := obj["choices"].([]any)[0].(map[string]any)
	if ch["finish_reason"] != nil {
		t.Fatalf("expected finish_reason null, got %#v", ch["finish_reason"])
	}
	delta := ch["delta"].(map[string]any)
	for _, k := range []string{"function_call", "tool_calls", "extra_fields", "refusal", "reasoning_content"} {
		if _, ok := delta[k]; ok {
			t.Fatalf("expected noise key %q stripped", k)
		}
	}
	if delta["content"] != "hi" {
		t.Fatalf("expected content preserved")
	}

	// Drops chunk when delta becomes empty and no finish_reason
	emptyRaw := []byte(`{"id":"1","choices":[{"index":0,"delta":{"function_call":{"name":"","arguments":""},"tool_calls":[]},"finish_reason":""}]}`)
	if _, keep := CleanChunk(emptyRaw); keep {
		t.Fatalf("expected empty delta chunk to be skipped")
	}

	// Normalizes usage cache aliases
	usageRaw := []byte(`{"id":"1","choices":[],"usage":{"prompt_tokens":100,"completion_tokens":10,"total_tokens":110,"prompt_tokens_details":{"cached_tokens":64},"cached_tokens":0}}`)
	cleanedU, keepU := CleanChunk(usageRaw)
	if !keepU {
		t.Fatalf("expected usage chunk kept")
	}
	var uObj map[string]any
	_ = json.Unmarshal(cleanedU, &uObj)
	u := uObj["usage"].(map[string]any)
	if u["cached_tokens"].(float64) != 64 || u["cache_read_input_tokens"].(float64) != 64 {
		t.Fatalf("expected cache aliases propagated to 64, got %v", u)
	}
}

func TestLeakedToolCallFilter(t *testing.T) {
	// 1. Ordinary prose including '<' is released immediately without buffering.
	f := NewLeakedToolCallFilter()
	acts := f.Feed("Check if a < b and c > d.")
	if len(acts) != 1 || acts[0].IsCalls || acts[0].Text != "Check if a < b and c > d." {
		t.Fatalf("ordinary prose was buffered or altered: %#v", acts)
	}
	if rem := f.Flush(); len(rem) != 0 {
		t.Fatalf("expected empty flush after prose, got %#v", rem)
	}

	// 2. Hybrid XML tool call split across chunks.
	f2 := NewLeakedToolCallFilter()
	var gotText strings.Builder
	var gotCalls []ParsedToolCall
	chunks := []string{
		"Let me run that. <run_",
		"code><parameter name=\"code\">print(1)</parameter>",
		"<parameter name=\"description\">test</|DSML| parameter></run_code></|DSML| calls> Done.",
	}
	for _, c := range chunks {
		for _, a := range f2.Feed(c) {
			if a.IsCalls {
				gotCalls = append(gotCalls, a.Calls...)
			} else {
				gotText.WriteString(a.Text)
			}
		}
	}
	for _, a := range f2.Flush() {
		if a.IsCalls {
			gotCalls = append(gotCalls, a.Calls...)
		} else {
			gotText.WriteString(a.Text)
		}
	}
	if len(gotCalls) != 1 || gotCalls[0].Name != "run_code" {
		t.Fatalf("expected recovered run_code call, got %#v", gotCalls)
	}
	var args map[string]string
	if err := json.Unmarshal([]byte(gotCalls[0].Arguments), &args); err != nil {
		t.Fatalf("invalid arguments JSON: %v", err)
	}
	if args["code"] != "print(1)" || args["description"] != "test" {
		t.Fatalf("unexpected args: %#v", args)
	}
	if !strings.Contains(gotText.String(), "Let me run that.") || !strings.Contains(gotText.String(), "Done.") {
		t.Fatalf("expected surrounding prose preserved, got %q", gotText.String())
	}

	// 3. <tool_call> JSON format
	f3 := NewLeakedToolCallFilter()
	acts3 := f3.Feed(`Checking <tool_call>{"name":"get_weather","arguments":{"city":"Tokyo"}}</tool_call>`)
	acts3 = append(acts3, f3.Flush()...)
	var calls3 []ParsedToolCall
	for _, a := range acts3 {
		if a.IsCalls {
			calls3 = append(calls3, a.Calls...)
		}
	}
	if len(calls3) != 1 || calls3[0].Name != "get_weather" || calls3[0].Arguments != `{"city":"Tokyo"}` {
		t.Fatalf("expected <tool_call> JSON call recovered, got %#v", calls3)
	}

	// 4. Full-width DSML format
	f4 := NewLeakedToolCallFilter()
	dsml := "Before <\uff5c\uff5cDSML\uff5c\uff5c calls><\uff5c\uff5cDSML\uff5c\uff5c invoke name=\"bash\"><\uff5c\uff5cDSML\uff5c\uff5c parameter name=\"cmd\">ls -la</\uff5c\uff5cDSML\uff5c\uff5c parameter></\uff5c\uff5cDSML\uff5c\uff5c invoke></\uff5c\uff5cDSML\uff5c\uff5c calls>"
	acts4 := append(f4.Feed(dsml), f4.Flush()...)
	var calls4 []ParsedToolCall
	for _, a := range acts4 {
		if a.IsCalls {
			calls4 = append(calls4, a.Calls...)
		}
	}
	if len(calls4) != 1 || calls4[0].Name != "bash" || !strings.Contains(calls4[0].Arguments, `"ls -la"`) {
		t.Fatalf("expected full-width DSML call recovered, got %#v", calls4)
	}
}

func TestStreamChatSSE(t *testing.T) {
	sseInput := strings.Join([]string{
		": keepalive",
		`data: {"id":"up-1","object":"chat.completion.chunk","model":"deepseek-v3.2","choices":[{"index":0,"delta":{"reasoning_content":"thinking...","function_call":{"name":"","arguments":""}},"finish_reason":""}]}`,
		`data: {"id":"up-2","object":"chat.completion.chunk","model":"deepseek-v3.2","choices":[{"index":0,"delta":{"content":"Hello "},"finish_reason":""}]}`,
		`data: {"id":"up-3","object":"chat.completion.chunk","model":"deepseek-v3.2","choices":[{"index":0,"delta":{"content":"world!"},"finish_reason":"stop"}],"usage":{"prompt_tokens":20,"completion_tokens":5,"total_tokens":25,"prompt_tokens_details":{"cached_tokens":10}}}`,
		`data: [DONE]`,
		"",
	}, "\n")

	rec := httptest.NewRecorder()
	start := time.Now().Add(-5 * time.Millisecond)
	res := StreamChatSSE(
		context.Background(),
		io.NopCloser(strings.NewReader(sseInput)),
		rec,
		rec,
		"deepseek-v3.2",
		start,
		5*time.Second,
	)

	if res.UpstreamErr != nil || res.ClientAborted {
		t.Fatalf("unexpected stream error: err=%v aborted=%v", res.UpstreamErr, res.ClientAborted)
	}
	if !res.Emitted || !res.HasFirst || res.FirstMS < 0 {
		t.Fatalf("expected emitted & TTFT tracked: %+v", res)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream; charset=utf-8" {
		t.Fatalf("unexpected Content-Type: %q", ct)
	}
	if rec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("missing CORS header")
	}

	// Parse emitted SSE frames
	lines := strings.Split(strings.TrimSpace(rec.Body.String()), "\n")
	var frames []map[string]any
	sawDone := false
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, "data: ") {
			t.Fatalf("unexpected SSE line: %q", line)
		}
		payload := strings.TrimPrefix(line, "data: ")
		if payload == "[DONE]" {
			sawDone = true
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(payload), &obj); err != nil {
			t.Fatalf("invalid frame JSON %q: %v", payload, err)
		}
		frames = append(frames, obj)
	}
	if !sawDone {
		t.Fatalf("missing trailing [DONE] frame")
	}
	if len(frames) < 5 {
		t.Fatalf("expected reasoning + 2 content + finish + usage frames, got %d: %s", len(frames), rec.Body.String())
	}

	// All frames must share one consistent chatcmpl-wb-<16hex> ID.
	firstID, _ := frames[0]["id"].(string)
	if !strings.HasPrefix(firstID, "chatcmpl-wb-") || len(firstID) != len("chatcmpl-wb-")+16 {
		t.Fatalf("unexpected unified chunk id: %q", firstID)
	}
	for i, fr := range frames {
		if fr["id"] != firstID {
			t.Fatalf("frame %d id=%v != %q", i, fr["id"], firstID)
		}
		// Non-trailing choice-bearing chunks must NOT carry in-band usage.
		if i < len(frames)-1 {
			choices := fr["choices"].([]any)
			if len(choices) > 0 {
				if _, hasUsage := fr["usage"]; hasUsage {
					t.Fatalf("frame %d carried in-band usage on choice chunk", i)
				}
			}
		}
	}

	// Penultimate frame must be finish chunk; last JSON frame must be empty-delta usage frame (v2.4.2).
	finishFrame := frames[len(frames)-2]
	finishChoice := finishFrame["choices"].([]any)[0].(map[string]any)
	if finishChoice["finish_reason"] != "stop" {
		t.Fatalf("expected trailing finish_reason=stop, got %v", finishChoice["finish_reason"])
	}
	usageFrame := frames[len(frames)-1]
	uChoices := usageFrame["choices"].([]any)
	if len(uChoices) != 1 {
		t.Fatalf("expected 1 empty-delta choice on trailing usage frame (v2.4.2), got %d", len(uChoices))
	}
	uChoice := uChoices[0].(map[string]any)
	if delta, ok := uChoice["delta"].(map[string]any); !ok || len(delta) != 0 || uChoice["finish_reason"] != nil {
		t.Fatalf("expected empty delta + nil finish_reason on usage frame, got %v", uChoice)
	}
	u := usageFrame["usage"].(map[string]any)
	if u["total_tokens"].(float64) != 25 || u["cache_read_input_tokens"].(float64) != 10 {
		t.Fatalf("unexpected trailing usage frame: %v", u)
	}
}

func TestStreamChatSSEIdleTimeout(t *testing.T) {
	pr, pw := io.Pipe()
	defer pw.Close()

	rec := httptest.NewRecorder()
	res := StreamChatSSE(
		context.Background(),
		pr,
		rec,
		rec,
		"deepseek-v3.2",
		time.Now(),
		40*time.Millisecond,
	)
	if !errors.Is(res.UpstreamErr, ErrStreamIdleTimeout) {
		t.Fatalf("expected ErrStreamIdleTimeout, got %v", res.UpstreamErr)
	}
	if strings.Contains(rec.Body.String(), "data: [DONE]") {
		t.Fatalf("timed-out stream must not emit [DONE], got %q", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "upstream_stream_error") {
		t.Fatalf("expected terminal error frame, got %q", rec.Body.String())
	}
}

type failingResponseWriter struct {
	header http.Header
	buf    bytes.Buffer
}

func (f *failingResponseWriter) Header() http.Header         { return f.header }
func (f *failingResponseWriter) WriteHeader(statusCode int)  {}
func (f *failingResponseWriter) Write(p []byte) (int, error) { return 0, errors.New("broken pipe") }

func TestStreamChatSSEClientAborted(t *testing.T) {
	sseInput := "data: {\"id\":\"1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
	fw := &failingResponseWriter{header: make(http.Header)}
	res := StreamChatSSE(
		context.Background(),
		io.NopCloser(strings.NewReader(sseInput)),
		fw,
		nil,
		"deepseek-v3.2",
		time.Now(),
		time.Second,
	)
	if !res.ClientAborted {
		t.Fatalf("expected ClientAborted=true on writer error, got %+v", res)
	}
}

func TestAggregateChatNonStream(t *testing.T) {
	sseInput := strings.Join([]string{
		`data: {"id":"cmpl-123","model":"deepseek-v3.2","choices":[{"index":0,"delta":{"reasoning_content":"Plan "}}]}`,
		`data: {"id":"cmpl-123","model":"deepseek-v3.2","choices":[{"index":0,"delta":{"reasoning_content":"now."}}]}`,
		`data: {"id":"cmpl-123","model":"deepseek-v3.2","choices":[{"index":0,"delta":{"content":"Result: ","function_call":{"name":"","arguments":""}}}]}`,
		`data: {"id":"cmpl-123","model":"deepseek-v3.2","choices":[{"index":0,"delta":{"content":"42","tool_calls":[{"index":0,"id":"call_abc","type":"function","function":{"name":"calc","arguments":"{\"x\":"}}]}}]}`,
		`data: {"id":"cmpl-123","model":"deepseek-v3.2","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"42}"}}]},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":8,"total_tokens":18,"prompt_tokens_details":{"cached_tokens":4}}}`,
		`data: [DONE]`,
		"",
	}, "\n")

	out, res := AggregateChatNonStream(
		context.Background(),
		io.NopCloser(strings.NewReader(sseInput)),
		"deepseek-v3.2",
		time.Now(),
		5*time.Second,
	)
	if res.UpstreamErr != nil || !res.Emitted || !res.HasFirst {
		t.Fatalf("unexpected StreamResult: %+v", res)
	}
	if out["id"] != "cmpl-123" || out["object"] != "chat.completion" || out["model"] != "deepseek-v3.2" {
		t.Fatalf("unexpected envelope: %v", out)
	}
	choice := out["choices"].([]any)[0].(map[string]any)
	if choice["finish_reason"] != "tool_calls" {
		t.Fatalf("expected finish_reason=tool_calls when tool_calls present, got %v", choice["finish_reason"])
	}
	msg := choice["message"].(map[string]any)
	if msg["content"] != "Result: 42" {
		t.Fatalf("unexpected content: %q", msg["content"])
	}
	if msg["reasoning_content"] != "Plan now." {
		t.Fatalf("unexpected reasoning_content: %q", msg["reasoning_content"])
	}
	tcs := msg["tool_calls"].([]any)
	if len(tcs) != 1 {
		t.Fatalf("expected 1 tool call, got %d", len(tcs))
	}
	tc0 := tcs[0].(map[string]any)
	fn := tc0["function"].(map[string]any)
	if tc0["id"] != "call_abc" || fn["name"] != "calc" || fn["arguments"] != `{"x":42}` {
		t.Fatalf("unexpected tool_call: %#v", tc0)
	}
	u := out["usage"].(map[string]any)
	if u["cached_tokens"] != 4 || u["cache_read_input_tokens"] != 4 {
		t.Fatalf("expected normalized cached_tokens=4, got %v", u)
	}
}

func TestAggregateChatNonStreamTruncatedToolCallAndFallbackUsage(t *testing.T) {
	// Stream truncated by max_tokens without [DONE] -> invalid JSON tool_call dropped.
	sseInput := strings.Join([]string{
		`data: {"id":"cmpl-trunc","choices":[{"index":0,"delta":{"content":"Partial answer","tool_calls":[{"index":0,"id":"call_bad","type":"function","function":{"name":"write","arguments":"{\"path\":\"foo"}}]},"finish_reason":"length"}]}`,
		"",
	}, "\n")

	out, res := AggregateChatNonStream(
		context.Background(),
		io.NopCloser(strings.NewReader(sseInput)),
		"deepseek-v3.2",
		time.Now(),
		5*time.Second,
	)
	if res.UpstreamErr != nil {
		t.Fatalf("unexpected error: %v", res.UpstreamErr)
	}
	choice := out["choices"].([]any)[0].(map[string]any)
	msg := choice["message"].(map[string]any)
	if _, hasTC := msg["tool_calls"]; hasTC {
		t.Fatalf("truncated tool call should have been dropped: %#v", msg["tool_calls"])
	}
	if out["usage"] == nil {
		t.Fatalf("expected estimated fallback usage when upstream omitted usage")
	}
}

func TestV215UpstreamSyncRepairs(t *testing.T) {
	// 1. SanitizeTools strips channel fingerprints from function descriptions.
	tools := []any{
		map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        "bash",
				"description": "You are Claude Code, Anthropic's official CLI for Claude. Runs in DeepSeek Harness 11128.",
			},
		},
	}
	sanTools := SanitizeTools(tools).([]any)
	desc := sanTools[0].(map[string]any)["function"].(map[string]any)["description"].(string)
	if strings.Contains(desc, "Claude Code") || !strings.Contains(desc, "DeepSeek Harness") || strings.Contains(desc, "11128") {
		t.Fatalf("tool description still contains fingerprint: %q", desc)
	}

	// 2. MergeAdjacentToolCalls preserves commentary text + ReorderEarlyToolResults fixes 11148 ordering.
	msgs := []any{
		map[string]any{"role": "user", "content": "hi"},
		map[string]any{"role": "tool", "tool_call_id": "c1", "content": "early result"},
		map[string]any{"role": "assistant", "content": "step 1", "tool_calls": []any{map[string]any{"id": "c1", "type": "function"}}},
		map[string]any{"role": "assistant", "content": "step 2", "tool_calls": []any{map[string]any{"id": "c2", "type": "function"}}},
		map[string]any{"role": "tool", "tool_call_id": "c2", "content": "second result"},
	}
	merged, ok := MergeAdjacentToolCalls(msgs)
	if !ok {
		t.Fatalf("expected adjacent tool_calls with commentary text to merge")
	}
	reordered, ok2 := ReorderEarlyToolResults(merged)
	if !ok2 {
		t.Fatalf("expected early tool result c1 moved after assistant batch")
	}
	// Expected order: user, merged-assistant(c1,c2, "step 1\nstep 2"), tool(c2), tool(c1)
	if reordered[1].(map[string]any)["role"] != "assistant" {
		t.Fatalf("expected assistant at index 1, got %v", reordered[1])
	}
	if reordered[1].(map[string]any)["content"] != "step 1\nstep 2" {
		t.Fatalf("expected merged assistant content, got %q", reordered[1].(map[string]any)["content"])
	}
	if reordered[2].(map[string]any)["role"] != "tool" || reordered[3].(map[string]any)["role"] != "tool" {
		t.Fatalf("expected both tool results behind assistant batch")
	}

	// 3. IntlModelAlias remaps deepseek-v4.1-flash -> deepseek-v4.1-flash-sg for intl only.
	if got := IntlModelAlias("deepseek-v4.1-flash", "intl"); got != "deepseek-v4.1-flash-sg" {
		t.Fatalf("IntlModelAlias(intl) = %q", got)
	}
	if got := IntlModelAlias("deepseek-v4.1-flash", "cn"); got != "deepseek-v4.1-flash" {
		t.Fatalf("IntlModelAlias(cn) = %q", got)
	}
}
