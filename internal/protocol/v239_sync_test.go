package protocol

import (
	"bytes"
	"context"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestV239SyncSanitizeRescueAndToolDedup(t *testing.T) {
	// 1. TraeCode sanitization (v2.2.3)
	in := "You are an interactive agent in TraeCode built to write code."
	out := SanitizeText(in, true)
	if strings.Contains(strings.ToLower(out), "traecode") {
		t.Fatalf("TraeCode not sanitized: %q", out)
	}
	if !strings.HasPrefix(out, "You are an interactive agent") {
		t.Fatalf("unexpected TraeCode replacement: %q", out)
	}

	// 2. Duplicate tool_call_id dedup + separated tool result relocation (v2.2.3)
	msgs := []any{
		map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"id": "c1"}}},
		map[string]any{"role": "user", "content": "stray reminder"},
		map[string]any{"role": "tool", "tool_call_id": "c1", "content": "first"},
		map[string]any{"role": "tool", "tool_call_id": "c1", "content": "duplicate"},
	}
	repaired, changed := ReorderEarlyToolResults(msgs)
	if !changed || len(repaired) != 3 {
		t.Fatalf("expected dedup+relocate to 3 msgs, got changed=%v len=%d", changed, len(repaired))
	}
	if repaired[1].(map[string]any)["role"] != "tool" || repaired[1].(map[string]any)["content"] != "first" {
		t.Fatalf("expected first tool result right after assistant, got %+v", repaired)
	}

	// 3. 14018 BalanceIsExhausted & 11-128 IsContentRescueError
	if !BalanceIsExhausted(`{"code":14018,"msg":"credit exhausted"}`) {
		t.Fatal("expected code 14018 to be detected as BalanceIsExhausted")
	}
	if !IsContentRescueError(400, `{"code":"11-128","msg":"unapproved channel"}`) {
		t.Fatal("expected 400/11-128 to trigger content rescue")
	}
	if IsContentRescueError(403, `{"code":11140,"msg":"account has been restricted"}`) {
		t.Fatal("11140 account restriction must NOT trigger content rescue")
	}

	// 4. 3-stage content rescue transformations + 30m cache
	cache := NewRescueCache()
	orig := map[string]any{
		"model": "deepseek-v4.1-flash",
		"messages": []any{
			map[string]any{"role": "system", "content": "Secret system prompt"},
			map[string]any{"role": "user", "content": "Hello"},
		},
	}
	s1 := ApplyRescueStage(orig, RescueSplitSystem)
	s1Msgs := s1["messages"].([]any)
	if len(s1Msgs) != 2 {
		t.Fatalf("stage 1 should merge system context into first user turn without adjacent user messages, got %d: %+v", len(s1Msgs), s1Msgs)
	}
	if s1Msgs[0].(map[string]any)["role"] != "system" || s1Msgs[1].(map[string]any)["role"] != "user" {
		t.Fatalf("unexpected stage 1 roles: %+v", s1Msgs)
	}
	if !strings.Contains(s1Msgs[1].(map[string]any)["content"].(string), "Secret system prompt") ||
		!strings.Contains(s1Msgs[1].(map[string]any)["content"].(string), "Hello") {
		t.Fatalf("stage 1 did not preserve both system context and user content: %+v", s1Msgs[1])
	}
	s2 := ApplyRescueStage(orig, RescueStripSystem)
	if len(s2["messages"].([]any)) != 1 || s2["messages"].([]any)[0].(map[string]any)["role"] != "user" {
		t.Fatalf("stage 2 should strip system completely, got %+v", s2["messages"])
	}
	key := RescueFingerprint("cn", "deepseek-v4.1-flash", "passthrough", orig)
	cache.Set(key, RescueSplitSystem)
	if got := cache.Get(key); got != RescueSplitSystem {
		t.Fatalf("cache.Get = %v, want RescueSplitSystem", got)
	}

	// 5. Adaptive intl alias (v2.3.6)
	t.Setenv("WB_INTL_MODEL_ALIAS", "")
	if got := IntlModelAliasAdaptive("deepseek-v4.1-flash", "intl", true); got != "deepseek-v4.1-flash" {
		t.Fatalf("adaptive with live base present should keep base, got %q", got)
	}
	if got := IntlModelAliasAdaptive("deepseek-v4.1-flash", "intl", false); got != "deepseek-v4.1-flash-sg" {
		t.Fatalf("adaptive without live base should remap to -sg, got %q", got)
	}
}


func TestV239HardeningUTF8ToolsSanitizeAndStreamErrors(t *testing.T) {
	// 1. UTF-8 safe truncation in Stage 1 (Chinese system prompt > 6000 bytes)
	chineseSys := strings.Repeat("中文提示词测试", 1000) // 21,000 bytes
	origCN := map[string]any{
		"model": "deepseek-v4.1-flash",
		"messages": []any{
			map[string]any{"role": "system", "content": chineseSys},
			map[string]any{"role": "user", "content": "你好"},
		},
		"tools": []any{
			map[string]any{
				"type": "function",
				"function": map[string]any{
					"name":        "bash",
					"description": "You are Claude Code tool description with fingerprint",
					"parameters":  map[string]any{"type": "object"},
				},
			},
		},
	}
	s1 := ApplyRescueStage(origCN, RescueSplitSystem)
	s1User := s1["messages"].([]any)[1].(map[string]any)["content"].(string)
	if !utf8.ValidString(s1User) {
		t.Fatal("stage 1 produced invalid UTF-8 after truncation")
	}

	// 2. Stage 3 neutralizes tool descriptions without mutating original tools
	s3 := ApplyRescueStage(origCN, RescueNeutralMinimal)
	s3Tools := s3["tools"].([]any)
	s3Desc := s3Tools[0].(map[string]any)["function"].(map[string]any)["description"].(string)
	if s3Desc != "Tool: bash" {
		t.Fatalf("stage 3 expected neutralized tool description 'Tool: bash', got %q", s3Desc)
	}
	origDesc := origCN["tools"].([]any)[0].(map[string]any)["function"].(map[string]any)["description"].(string)
	if !strings.Contains(origDesc, "Claude Code") {
		t.Fatalf("stage 3 mutated original tools slice: %q", origDesc)
	}

	// 3. Sanitize precision: do not swallow code lines on cch=0 / cc_count=1, but strip real billing headers
	codeLine := "error 11128: int cch=0, len=5; cc_count=1 + 2"
	sanitizedCode := SanitizeText(codeLine, false)
	if !strings.Contains(sanitizedCode, "cch=0, len=5;") || !strings.Contains(sanitizedCode, "+ 2") {
		t.Fatalf("sanitizer corrupted code line: %q", sanitizedCode)
	}
	abbrevHdr := "x-anthropic-billing-hdr: cc_version=2.1; cch=9f3a1; hello"
	if !HasFingerprint(abbrevHdr, false) {
		t.Fatalf("expected HasFingerprint true for abbreviated billing header")
	}
	cleanedHdr := SanitizeText(abbrevHdr, false)
	if strings.Contains(cleanedHdr, "9f3a1") || strings.Contains(cleanedHdr, "cc_version") {
		t.Fatalf("billing header tokens survived: %q", cleanedHdr)
	}
	if HasFingerprint("int cch=0;", false) {
		t.Fatalf("normal code cch=0 should not trigger HasFingerprint")
	}

	// 4. StreamChatSSE intercepts bare mid-stream 11103 error and suppresses [DONE]
	sseBody := "data: {\"code\":11103,\"msg\":\"model temporarily invalid\"}\n\ndata: [DONE]\n\n"
	rec := httptest.NewRecorder()
	res := StreamChatSSE(
		context.Background(),
		io.NopCloser(strings.NewReader(sseBody)),
		rec,
		nil,
		"deepseek-v4.1-flash",
		time.Now(),
		5*time.Second,
	)
	if res.UpstreamErr == nil {
		t.Fatal("expected StreamChatSSE to report UpstreamErr on mid-stream code 11103")
	}
	outBody := rec.Body.String()
	if strings.Contains(outBody, "[DONE]") {
		t.Fatalf("StreamChatSSE must NOT emit [DONE] after mid-stream error, got: %s", outBody)
	}
	if !strings.Contains(outBody, `"invalid_request_error"`) || !strings.Contains(outBody, "11103") {
		t.Fatalf("expected normalized invalid_request_error frame for 11103, got: %s", outBody)
	}

	// 5. AggregateChatNonStream reports UpstreamErr on bare mid-stream 11152 error
	chatObj, aggRes := AggregateChatNonStream(
		context.Background(),
		io.NopCloser(bytes.NewBufferString("data: {\"code\":11152,\"msg\":\"request rejected\"}\n\n")),
		"deepseek-v4.1-flash",
		time.Now(),
		5*time.Second,
	)
	if chatObj != nil || aggRes.UpstreamErr == nil {
		t.Fatalf("AggregateChatNonStream should fail on 11152, got obj=%v err=%v", chatObj, aggRes.UpstreamErr)
	}
}
