package protocol

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type parsedSSEEvent struct {
	Event string
	Raw   string
	Data  map[string]any
}

func parseTypedSSE(t *testing.T, body string) []parsedSSEEvent {
	t.Helper()
	blocks := strings.Split(body, "\n\n")
	var events []parsedSSEEvent
	for _, blk := range blocks {
		blk = strings.TrimSpace(blk)
		if blk == "" {
			continue
		}
		var ev parsedSSEEvent
		for _, line := range strings.Split(blk, "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "event:") {
				ev.Event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			} else if strings.HasPrefix(line, "data:") {
				ev.Raw = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			}
		}
		if ev.Raw != "" {
			obj, err := decodeJSONObject([]byte(ev.Raw))
			if err != nil {
				t.Fatalf("failed to decode SSE data JSON %q: %v", ev.Raw, err)
			}
			ev.Data = obj
		}
		events = append(events, ev)
	}
	return events
}

func makeUpstreamSSE(chunks ...string) io.ReadCloser {
	var b strings.Builder
	for _, c := range chunks {
		b.WriteString("data: ")
		b.WriteString(c)
		b.WriteString("\n\n")
	}
	b.WriteString("data: [DONE]\n\n")
	return io.NopCloser(strings.NewReader(b.String()))
}

// ---------------------------------------------------------------------------
// responses.go tests
// ---------------------------------------------------------------------------

func TestResponsesToChatFull(t *testing.T) {
	payload := map[string]any{
		"model":             "gpt-5.6-sol",
		"stream":            true,
		"instructions":      "You are a concise coding assistant.",
		"max_output_tokens": 2048,
		"temperature":       0.2,
		"top_p":             0.9,
		"store":             true,
		"truncation":        "auto",
		"metadata":          map[string]any{"trace_id": "tr_123"},
		"reasoning":         map[string]any{"effort": "high"},
		"tool_choice":       map[string]any{"type": "function", "name": "read_file"},
		"tools": []any{
			map[string]any{
				"type":        "function",
				"name":        "read_file",
				"description": "Read a file from disk",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"path": map[string]any{"type": "string"},
					},
					"required": []any{"path"},
				},
			},
		},
		"input": []any{
			map[string]any{
				"type": "item_reference",
				"id":   "item_ref_999",
			},
			map[string]any{
				"type": "message",
				"role": "user",
				"content": []any{
					map[string]any{"type": "input_text", "text": "Inspect this screenshot:"},
					map[string]any{"type": "input_image", "image_url": "https://example.com/a.png"},
				},
			},
			map[string]any{
				"type": "reasoning",
				"summary": []any{
					map[string]any{"type": "summary_text", "text": "Need to inspect the file first."},
				},
			},
			map[string]any{
				"type":      "function_call",
				"call_id":   "call_abc",
				"name":      "read_file",
				"arguments": `{"path":"main.go"}`,
			},
			map[string]any{
				"type":    "function_call_output",
				"call_id": "call_abc",
				"output":  "package main",
			},
			map[string]any{
				"type": "message",
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "output_text", "text": "Done reading."},
				},
			},
		},
	}

	chatReq, meta, err := ResponsesToChat(payload)
	if err != nil {
		t.Fatalf("ResponsesToChat failed: %v", err)
	}

	if chatReq["model"] != "gpt-5.6-sol" {
		t.Fatalf("model mismatch: got %v", chatReq["model"])
	}
	if chatReq["stream"] != true {
		t.Fatalf("expected stream=true, got %v", chatReq["stream"])
	}
	if toInt64Strict(chatReq["max_tokens"]) != 2048 {
		t.Fatalf("expected max_tokens=2048, got %v", chatReq["max_tokens"])
	}
	if chatReq["reasoning_effort"] != "high" {
		t.Fatalf("expected reasoning_effort=high, got %v", chatReq["reasoning_effort"])
	}
	if meta.Instructions != "You are a concise coding assistant." || meta.ReasoningEffort != "high" || !meta.Store || meta.Truncation != "auto" {
		t.Fatalf("unexpected ResponsesMeta: %+v", meta)
	}
	if meta.Metadata["trace_id"] != "tr_123" {
		t.Fatalf("metadata not preserved: %+v", meta.Metadata)
	}

	// Verify tools conversion from flat Responses format to Chat format.
	tools, ok := chatReq["tools"].([]any)
	if !ok || len(tools) != 1 {
		t.Fatalf("expected 1 converted tool, got %#v", chatReq["tools"])
	}
	tool0 := tools[0].(map[string]any)
	if tool0["type"] != "function" {
		t.Fatalf("expected function tool type, got %v", tool0["type"])
	}
	fn0 := tool0["function"].(map[string]any)
	if fn0["name"] != "read_file" || fn0["description"] != "Read a file from disk" {
		t.Fatalf("unexpected converted tool function: %#v", fn0)
	}

	// Verify tool_choice conversion.
	tc := chatReq["tool_choice"].(map[string]any)
	if tc["type"] != "function" || tc["function"].(map[string]any)["name"] != "read_file" {
		t.Fatalf("unexpected converted tool_choice: %#v", tc)
	}

	// Verify messages sequence: system, user (multimodal), assistant (reasoning+tool_call), tool, assistant (text).
	msgs := chatReq["messages"].([]any)
	if len(msgs) != 5 {
		t.Fatalf("expected 5 messages (item_reference skipped), got %d: %#v", len(msgs), msgs)
	}
	if msgs[0].(map[string]any)["role"] != "system" {
		t.Fatalf("expected system message first, got %#v", msgs[0])
	}
	userParts, ok := msgs[1].(map[string]any)["content"].([]any)
	if !ok || len(userParts) != 2 {
		t.Fatalf("expected multimodal user content parts, got %#v", msgs[1])
	}
	if userParts[1].(map[string]any)["type"] != "image_url" {
		t.Fatalf("expected image_url part, got %#v", userParts[1])
	}
	asstCall := msgs[2].(map[string]any)
	if asstCall["role"] != "assistant" || asstCall["reasoning_content"] != "Need to inspect the file first." {
		t.Fatalf("expected assistant message with reasoning_content, got %#v", asstCall)
	}
	if len(asstCall["tool_calls"].([]any)) != 1 {
		t.Fatalf("expected 1 tool call, got %#v", asstCall["tool_calls"])
	}
	toolMsg := msgs[3].(map[string]any)
	if toolMsg["role"] != "tool" || toolMsg["tool_call_id"] != "call_abc" || toolMsg["content"] != "package main" {
		t.Fatalf("unexpected tool output message: %#v", toolMsg)
	}
	asstText := msgs[4].(map[string]any)
	if asstText["role"] != "assistant" || asstText["content"] != "Done reading." {
		t.Fatalf("unexpected final assistant message: %#v", asstText)
	}
}

func TestResponsesToChatStringInputAndNilError(t *testing.T) {
	if _, _, err := ResponsesToChat(nil); err == nil {
		t.Fatalf("expected error on nil payload")
	}
	chatReq, _, err := ResponsesToChat(map[string]any{
		"model":  "deepseek-v4-pro",
		"stream": false,
		"input":  "hello world",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if chatReq["stream"] != false {
		t.Fatalf("expected stream=false, got %v", chatReq["stream"])
	}
	msgs := chatReq["messages"].([]any)
	if len(msgs) != 1 || msgs[0].(map[string]any)["content"] != "hello world" {
		t.Fatalf("unexpected messages: %#v", msgs)
	}
}

func TestStreamResponsesSSE_TextReasoningAndIntegerUsage(t *testing.T) {
	upstream := makeUpstreamSSE(
		`{"id":"c1","object":"chat.completion.chunk","model":"deepseek-v4-pro","choices":[{"index":0,"delta":{"reasoning_content":"Think step 1."},"finish_reason":""}]}`,
		`{"id":"c1","object":"chat.completion.chunk","model":"deepseek-v4-pro","choices":[{"index":0,"delta":{"reasoning_content":" Step 2."},"finish_reason":null}]}`,
		`{"id":"c1","object":"chat.completion.chunk","model":"deepseek-v4-pro","choices":[{"index":0,"delta":{"content":"Hello "},"finish_reason":null}]}`,
		`{"id":"c1","object":"chat.completion.chunk","model":"deepseek-v4-pro","choices":[{"index":0,"delta":{"content":"world!"},"finish_reason":"stop"}]}`,
		// Float token values from upstream must be emitted as strict integers!
		`{"id":"c1","object":"chat.completion.chunk","model":"deepseek-v4-pro","choices":[{"index":0,"delta":{},"finish_reason":null}],"usage":{"prompt_tokens":123.0,"completion_tokens":45.0,"total_tokens":168.0,"prompt_tokens_details":{"cached_tokens":12.0},"completion_tokens_details":{"reasoning_tokens":7.0}}}`,
	)

	rec := httptest.NewRecorder()
	meta := ResponsesMeta{
		Instructions:    "Be helpful.",
		ReasoningEffort: "high",
		Metadata:        map[string]any{"env": "test"},
	}

	res := StreamResponsesSSE(context.Background(), upstream, rec, rec, "deepseek-v4-pro", meta, time.Now(), 5*time.Second)
	if res.UpstreamErr != nil || res.ClientAborted {
		t.Fatalf("unexpected stream error: %+v", res)
	}
	if !res.Emitted || !res.HasFirst {
		t.Fatalf("expected Emitted and HasFirst true, got %+v", res)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200, got %d", rec.Code)
	}

	events := parseTypedSSE(t, rec.Body.String())
	gotNames := make([]string, 0, len(events))
	var prevSeq int64
	var completedEv *parsedSSEEvent
	for i := range events {
		ev := &events[i]
		gotNames = append(gotNames, ev.Event)
		seqNum := toInt64Strict(ev.Data["sequence_number"])
		if seqNum != prevSeq+1 {
			t.Fatalf("sequence_number not strictly monotonic at event %d (%s): got %d want %d", i, ev.Event, seqNum, prevSeq+1)
		}
		prevSeq = seqNum
		if ev.Event == "response.completed" {
			completedEv = ev
		}
	}

	wantOrder := []string{
		"response.created",
		"response.in_progress",
		"response.output_item.added",
		"response.reasoning_summary_part.added",
		"response.reasoning_summary_text.delta",
		"response.reasoning_summary_text.delta",
		"response.reasoning_summary_text.done",
		"response.reasoning_summary_part.done",
		"response.output_item.done",
		"response.output_item.added",
		"response.content_part.added",
		"response.output_text.delta",
		"response.output_text.delta",
		"response.output_text.done",
		"response.content_part.done",
		"response.output_item.done",
		"response.completed",
	}
	if len(gotNames) != len(wantOrder) {
		t.Fatalf("event count mismatch:\ngot  (%d): %v\nwant (%d): %v", len(gotNames), gotNames, len(wantOrder), wantOrder)
	}
	for i := range wantOrder {
		if gotNames[i] != wantOrder[i] {
			t.Fatalf("event[%d] mismatch: got %q, want %q (all=%v)", i, gotNames[i], wantOrder[i], gotNames)
		}
	}

	if completedEv == nil {
		t.Fatalf("missing response.completed event")
	}

	// Verify strict integer JSON encoding for usage (no ".0" floats allowed!).
	if strings.Contains(completedEv.Raw, ".0") {
		t.Fatalf("response.completed contains floating-point number: %s", completedEv.Raw)
	}
	respObj := completedEv.Data["response"].(map[string]any)
	if respObj["output_text"] != "Hello world!" {
		t.Fatalf("unexpected output_text: %v", respObj["output_text"])
	}
	usage := respObj["usage"].(map[string]any)
	checkExactIntNumber := func(m map[string]any, key string, want string) {
		t.Helper()
		num, ok := m[key].(json.Number)
		if !ok {
			t.Fatalf("usage.%s not json.Number: %T (%v)", key, m[key], m[key])
		}
		if num.String() != want {
			t.Fatalf("usage.%s = %q, want strict integer %q", key, num.String(), want)
		}
	}
	checkExactIntNumber(usage, "input_tokens", "123")
	checkExactIntNumber(usage, "output_tokens", "45")
	checkExactIntNumber(usage, "total_tokens", "168")
	checkExactIntNumber(usage["input_tokens_details"].(map[string]any), "cached_tokens", "12")
	checkExactIntNumber(usage["output_tokens_details"].(map[string]any), "reasoning_tokens", "7")
}

func TestStreamResponsesSSE_ToolCallsAndLeakedCalls(t *testing.T) {
	upstream := makeUpstreamSSE(
		`{"id":"c2","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"run_cmd","arguments":"{\"cmd\":"}}]},"finish_reason":null}]}`,
		`{"id":"c2","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"ls -la\"}"}}]},"finish_reason":"tool_calls"}]}`,
		`{"id":"c2","choices":[],"usage":{"prompt_tokens":50,"completion_tokens":20,"total_tokens":70}}`,
	)

	rec := httptest.NewRecorder()
	res := StreamResponsesSSE(context.Background(), upstream, rec, rec, "gpt-5.6-sol", ResponsesMeta{}, time.Now(), 5*time.Second)
	if res.UpstreamErr != nil {
		t.Fatalf("unexpected error: %v", res.UpstreamErr)
	}

	events := parseTypedSSE(t, rec.Body.String())
	var sawAdded, sawDelta1, sawDelta2, sawDone, sawItemDone, sawCompleted bool
	for _, ev := range events {
		switch ev.Event {
		case "response.output_item.added":
			item := ev.Data["item"].(map[string]any)
			if item["type"] == "function_call" && item["name"] == "run_cmd" && item["call_id"] == "call_1" {
				sawAdded = true
			}
		case "response.function_call_arguments.delta":
			d := ev.Data["delta"].(string)
			if d == `{"cmd":` {
				sawDelta1 = true
			}
			if d == `"ls -la"}` {
				sawDelta2 = true
			}
		case "response.function_call_arguments.done":
			if ev.Data["arguments"] == `{"cmd":"ls -la"}` {
				sawDone = true
			}
		case "response.output_item.done":
			item := ev.Data["item"].(map[string]any)
			if item["type"] == "function_call" && item["arguments"] == `{"cmd":"ls -la"}` && item["status"] == "completed" {
				sawItemDone = true
			}
		case "response.completed":
			sawCompleted = true
			resp := ev.Data["response"].(map[string]any)
			outs := resp["output"].([]any)
			if len(outs) != 1 || outs[0].(map[string]any)["type"] != "function_call" {
				t.Fatalf("expected 1 function_call output, got %#v", outs)
			}
		}
	}
	if !(sawAdded && sawDelta1 && sawDelta2 && sawDone && sawItemDone && sawCompleted) {
		t.Fatalf("missing expected tool_call events: added=%v d1=%v d2=%v done=%v itemDone=%v completed=%v\nbody=%s",
			sawAdded, sawDelta1, sawDelta2, sawDone, sawItemDone, sawCompleted, rec.Body.String())
	}

	// Verify leaked XML/DSML tool call recovery inside StreamResponsesSSE.
	leakedUpstream := makeUpstreamSSE(
		`{"id":"c3","choices":[{"index":0,"delta":{"content":"Let me check. <tool_call>{\"name\":\"ping\",\"arguments\":{\"host\":\"1.1.1.1\"}}</tool_call>"},"finish_reason":"stop"}]}`,
	)
	rec2 := httptest.NewRecorder()
	StreamResponsesSSE(context.Background(), leakedUpstream, rec2, rec2, "deepseek-v4-pro", ResponsesMeta{}, time.Now(), 5*time.Second)
	events2 := parseTypedSSE(t, rec2.Body.String())
	recovered := false
	for _, ev := range events2 {
		if ev.Event == "response.function_call_arguments.done" && ev.Data["arguments"] == `{"host":"1.1.1.1"}` {
			recovered = true
		}
	}
	if !recovered {
		t.Fatalf("expected leaked tool_call to be recovered in StreamResponsesSSE, body=%s", rec2.Body.String())
	}
}

func TestAggregateResponsesNonStream(t *testing.T) {
	upstream := makeUpstreamSSE(
		`{"id":"chatcmpl-1","model":"deepseek-v4-pro","choices":[{"index":0,"delta":{"reasoning_content":"Thinking..."},"finish_reason":null}]}`,
		`{"id":"chatcmpl-1","model":"deepseek-v4-pro","choices":[{"index":0,"delta":{"content":"Final answer."},"finish_reason":null}]}`,
		`{"id":"chatcmpl-1","model":"deepseek-v4-pro","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_x","type":"function","function":{"name":"lookup","arguments":"{\"q\":\"go\"}"}}]},"finish_reason":"tool_calls"}]}`,
		`{"id":"chatcmpl-1","model":"deepseek-v4-pro","choices":[],"usage":{"prompt_tokens":80.0,"completion_tokens":30.0,"total_tokens":110.0,"prompt_cache_hit_tokens":20.0,"completion_tokens_details":{"reasoning_tokens":10.0}}}`,
	)

	meta := ResponsesMeta{
		Instructions:    "System note",
		ReasoningEffort: "medium",
		Tools:           []any{map[string]any{"type": "function", "name": "lookup"}},
		ToolChoice:      "auto",
		Metadata:        map[string]any{"k": "v"},
	}

	obj, res := AggregateResponsesNonStream(context.Background(), upstream, "deepseek-v4-pro", meta, time.Now(), 5*time.Second)
	if res.UpstreamErr != nil || !res.Emitted {
		t.Fatalf("unexpected StreamResult: %+v", res)
	}
	if obj["object"] != "response" || obj["status"] != "completed" || obj["output_text"] != "Final answer." {
		t.Fatalf("unexpected response header: %#v", obj)
	}
	if !strings.HasPrefix(stringFromAny(obj["id"]), "resp_") {
		t.Fatalf("expected resp_ prefix id, got %v", obj["id"])
	}
	outputs := obj["output"].([]any)
	if len(outputs) != 3 {
		t.Fatalf("expected 3 output items (reasoning, function_call, message), got %d: %#v", len(outputs), outputs)
	}
	if outputs[0].(map[string]any)["type"] != "reasoning" {
		t.Fatalf("expected reasoning first, got %#v", outputs[0])
	}
	if outputs[1].(map[string]any)["type"] != "function_call" {
		t.Fatalf("expected function_call second, got %#v", outputs[1])
	}
	if outputs[2].(map[string]any)["type"] != "message" {
		t.Fatalf("expected message third, got %#v", outputs[2])
	}

	// Verify serialized JSON has strict integer usage tokens.
	raw, err := EncodeCompactJSON(obj, false)
	if err != nil {
		t.Fatalf("EncodeCompactJSON failed: %v", err)
	}
	if !bytes.Contains(raw, []byte(`"input_tokens":80`)) ||
		!bytes.Contains(raw, []byte(`"cached_tokens":20`)) ||
		!bytes.Contains(raw, []byte(`"output_tokens":30`)) ||
		!bytes.Contains(raw, []byte(`"reasoning_tokens":10`)) ||
		!bytes.Contains(raw, []byte(`"total_tokens":110`)) {
		t.Fatalf("usage did not serialize with strict integers: %s", string(raw))
	}
}

// ---------------------------------------------------------------------------
// messages.go tests
// ---------------------------------------------------------------------------

func TestMessagesToChatFull(t *testing.T) {
	payload := map[string]any{
		"model":          "claude-sonnet-4",
		"max_tokens":     4096,
		"temperature":    0.3,
		"top_p":          0.95,
		"stream":         true,
		"stop_sequences": []any{"END", "STOP"},
		"metadata":       map[string]any{"user_id": "u_42"},
		"thinking": map[string]any{
			"type":          "enabled",
			"budget_tokens": 16000,
		},
		"system": []any{
			map[string]any{"type": "text", "text": "Rule 1"},
			map[string]any{"type": "text", "text": "Rule 2"},
		},
		"tools": []any{
			map[string]any{
				"name":        "get_weather",
				"description": "Fetch weather by city",
				"input_schema": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"city": map[string]any{"type": "string"},
					},
					"required": []any{"city"},
				},
			},
		},
		"tool_choice": map[string]any{
			"type":                      "tool",
			"name":                      "get_weather",
			"disable_parallel_tool_use": true,
		},
		"messages": []any{
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "text", "text": "What is in these images?"},
					map[string]any{
						"type": "image",
						"source": map[string]any{
							"type":       "base64",
							"media_type": "image/jpeg",
							"data":       "QUJD",
						},
					},
					map[string]any{
						"type": "image",
						"source": map[string]any{
							"type": "url",
							"url":  "https://example.com/pic.png",
						},
					},
				},
			},
			map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "thinking", "thinking": "Let me check the weather."},
					map[string]any{"type": "text", "text": "Checking now."},
					map[string]any{
						"type":  "tool_use",
						"id":    "toolu_01",
						"name":  "get_weather",
						"input": map[string]any{"city": "Tokyo"},
					},
				},
			},
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{
						"type":        "tool_result",
						"tool_use_id": "toolu_01",
						"content":     "Sunny, 24C",
					},
					map[string]any{
						"type": "text",
						"text": "Thanks!",
					},
				},
			},
		},
	}

	chatReq, err := MessagesToChat(payload)
	if err != nil {
		t.Fatalf("MessagesToChat failed: %v", err)
	}

	if chatReq["model"] != "claude-sonnet-4" || chatReq["stream"] != true {
		t.Fatalf("unexpected model/stream: %#v", chatReq)
	}
	if toInt64Strict(chatReq["max_tokens"]) != 4096 {
		t.Fatalf("expected max_tokens=4096, got %v", chatReq["max_tokens"])
	}
	if chatReq["reasoning_effort"] != "high" {
		t.Fatalf("expected budget_tokens=16000 -> reasoning_effort=high, got %v", chatReq["reasoning_effort"])
	}
	if chatReq["parallel_tool_calls"] != false {
		t.Fatalf("expected parallel_tool_calls=false, got %v", chatReq["parallel_tool_calls"])
	}
	if chatReq["user"] != "u_42" {
		t.Fatalf("expected user=u_42, got %v", chatReq["user"])
	}
	stops := chatReq["stop"].([]any)
	if len(stops) != 2 || stops[0] != "END" || stops[1] != "STOP" {
		t.Fatalf("unexpected stop: %#v", stops)
	}
	tc := chatReq["tool_choice"].(map[string]any)
	if tc["type"] != "function" || tc["function"].(map[string]any)["name"] != "get_weather" {
		t.Fatalf("unexpected tool_choice: %#v", tc)
	}

	// Tools check.
	tools := chatReq["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("expected 1 tool, got %#v", tools)
	}
	fn := tools[0].(map[string]any)["function"].(map[string]any)
	if fn["name"] != "get_weather" || fn["description"] != "Fetch weather by city" {
		t.Fatalf("unexpected tool function: %#v", fn)
	}

	// Messages check: system, user (multimodal), assistant (thinking+text+tool_calls), tool, user ("Thanks!").
	msgs := chatReq["messages"].([]any)
	if len(msgs) != 5 {
		t.Fatalf("expected 5 messages, got %d: %#v", len(msgs), msgs)
	}
	if msgs[0].(map[string]any)["content"] != "Rule 1\nRule 2" {
		t.Fatalf("unexpected system content: %#v", msgs[0])
	}
	u1Parts := msgs[1].(map[string]any)["content"].([]any)
	if len(u1Parts) != 3 {
		t.Fatalf("expected 3 multimodal parts, got %#v", u1Parts)
	}
	if u1Parts[1].(map[string]any)["image_url"].(map[string]any)["url"] != "data:image/jpeg;base64,QUJD" {
		t.Fatalf("base64 image mismatch: %#v", u1Parts[1])
	}
	if u1Parts[2].(map[string]any)["image_url"].(map[string]any)["url"] != "https://example.com/pic.png" {
		t.Fatalf("url image mismatch: %#v", u1Parts[2])
	}
	asst := msgs[2].(map[string]any)
	if asst["reasoning_content"] != "Let me check the weather." {
		t.Fatalf("expected thinking -> reasoning_content, got %#v", asst)
	}
	if asst["content"] != "Checking now." {
		t.Fatalf("expected assistant text content, got %#v", asst)
	}
	tcs := asst["tool_calls"].([]any)
	if len(tcs) != 1 || tcs[0].(map[string]any)["id"] != "toolu_01" {
		t.Fatalf("unexpected tool_calls: %#v", tcs)
	}
	toolRes := msgs[3].(map[string]any)
	if toolRes["role"] != "tool" || toolRes["tool_call_id"] != "toolu_01" || toolRes["content"] != "Sunny, 24C" {
		t.Fatalf("unexpected tool result: %#v", toolRes)
	}
	u2 := msgs[4].(map[string]any)
	if u2["role"] != "user" || u2["content"] != "Thanks!" {
		t.Fatalf("unexpected follow-up user message: %#v", u2)
	}
}

func TestMessagesToChatToolChoicesAndThinkingDisabledAndErrors(t *testing.T) {
	// Tool choice variants + thinking disabled.
	for _, tc := range []struct {
		in   any
		want string
	}{
		{map[string]any{"type": "auto"}, "auto"},
		{map[string]any{"type": "any"}, "required"},
		{map[string]any{"type": "none"}, "none"},
		{"any", "required"},
	} {
		chatReq, err := MessagesToChat(map[string]any{
			"model":       "deepseek-v4-pro",
			"system":      "Plain system",
			"tool_choice": tc.in,
			"thinking":    map[string]any{"type": "disabled"},
			"messages":    []any{map[string]any{"role": "user", "content": "hi"}},
		})
		if err != nil {
			t.Fatalf("unexpected error for tool_choice %#v: %v", tc.in, err)
		}
		if chatReq["tool_choice"] != tc.want {
			t.Fatalf("tool_choice %#v -> got %v, want %v", tc.in, chatReq["tool_choice"], tc.want)
		}
		if chatReq["reasoning_effort"] != "none" {
			t.Fatalf("expected reasoning_effort=none for thinking.disabled, got %v", chatReq["reasoning_effort"])
		}
	}

	// Validation error cases.
	for _, bad := range []map[string]any{
		nil,
		{"messages": []any{map[string]any{"role": "user", "content": "hi"}}},
		{"model": "m", "messages": "not-a-list"},
		{"model": "m", "messages": []any{}},
		{"model": "m", "messages": []any{map[string]any{"role": "tool", "content": "x"}}},
	} {
		if _, err := MessagesToChat(bad); err == nil {
			t.Fatalf("expected validation error for payload %#v", bad)
		}
	}
}

func TestStreamMessagesSSE_ThinkingTextToolUseAndStopReasons(t *testing.T) {
	// Case 1: Thinking + Text + Tool Use -> stop_reason: tool_use.
	upstream := makeUpstreamSSE(
		`{"id":"chatcmpl-9","model":"deepseek-v4-pro","choices":[{"index":0,"delta":{"reasoning_content":"Plan A."},"finish_reason":null}]}`,
		`{"id":"chatcmpl-9","model":"deepseek-v4-pro","choices":[{"index":0,"delta":{"content":"Calling tool."},"finish_reason":null}]}`,
		`{"id":"chatcmpl-9","model":"deepseek-v4-pro","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"toolu_99","type":"function","function":{"name":"search","arguments":"{\"q\":"}}]},"finish_reason":null}]}`,
		`{"id":"chatcmpl-9","model":"deepseek-v4-pro","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"golang\"}"}}]},"finish_reason":"tool_calls"}]}`,
		`{"id":"chatcmpl-9","model":"deepseek-v4-pro","choices":[],"usage":{"prompt_tokens":100,"completion_tokens":40,"total_tokens":140,"prompt_cache_hit_tokens":30}}`,
	)

	rec := httptest.NewRecorder()
	res := StreamMessagesSSE(context.Background(), upstream, rec, rec, "deepseek-v4-pro", time.Now(), 5*time.Second)
	if res.UpstreamErr != nil || !res.Emitted {
		t.Fatalf("unexpected StreamResult: %+v", res)
	}

	events := parseTypedSSE(t, rec.Body.String())
	gotTypes := make([]string, 0, len(events))
	var msgDelta *parsedSSEEvent
	for i := range events {
		ev := &events[i]
		gotTypes = append(gotTypes, ev.Event)
		if ev.Data["type"] != ev.Event {
			t.Fatalf("event %q has mismatched data.type %v", ev.Event, ev.Data["type"])
		}
		if ev.Event == "message_delta" {
			msgDelta = ev
		}
	}

	wantTypes := []string{
		"message_start",
		"content_block_start", // 0: thinking
		"content_block_delta", // 0: thinking_delta
		"content_block_stop",  // 0
		"content_block_start", // 1: text
		"content_block_delta", // 1: text_delta
		"content_block_stop",  // 1
		"content_block_start", // 2: tool_use
		"content_block_delta", // 2: input_json_delta
		"content_block_delta", // 2: input_json_delta
		"content_block_stop",  // 2
		"message_delta",
		"message_stop",
	}
	if len(gotTypes) != len(wantTypes) {
		t.Fatalf("event count mismatch:\ngot  (%d): %v\nwant (%d): %v", len(gotTypes), gotTypes, len(wantTypes), wantTypes)
	}
	for i := range wantTypes {
		if gotTypes[i] != wantTypes[i] {
			t.Fatalf("event[%d] mismatch: got %q, want %q", i, gotTypes[i], wantTypes[i])
		}
	}

	if msgDelta == nil {
		t.Fatalf("missing message_delta event")
	}
	deltaObj := msgDelta.Data["delta"].(map[string]any)
	if deltaObj["stop_reason"] != "tool_use" {
		t.Fatalf("expected stop_reason=tool_use, got %v", deltaObj["stop_reason"])
	}
	usage := msgDelta.Data["usage"].(map[string]any)
	// prompt_tokens=100, cache_read=30 => uncached input_tokens=70
	if toInt64Strict(usage["input_tokens"]) != 70 ||
		toInt64Strict(usage["cache_read_input_tokens"]) != 30 ||
		toInt64Strict(usage["output_tokens"]) != 40 {
		t.Fatalf("unexpected Anthropic usage: %#v", usage)
	}

	// Case 2: finish_reason="length" -> stop_reason="max_tokens".
	upstreamLen := makeUpstreamSSE(
		`{"id":"chatcmpl-len","model":"deepseek-v4-pro","choices":[{"index":0,"delta":{"content":"Truncated"},"finish_reason":"length"}]}`,
	)
	recLen := httptest.NewRecorder()
	StreamMessagesSSE(context.Background(), upstreamLen, recLen, recLen, "deepseek-v4-pro", time.Now(), 5*time.Second)
	eventsLen := parseTypedSSE(t, recLen.Body.String())
	foundMaxTokens := false
	for _, ev := range eventsLen {
		if ev.Event == "message_delta" {
			if ev.Data["delta"].(map[string]any)["stop_reason"] == "max_tokens" {
				foundMaxTokens = true
			}
		}
	}
	if !foundMaxTokens {
		t.Fatalf("expected stop_reason=max_tokens for finish_reason=length, body=%s", recLen.Body.String())
	}

	// Case 3: finish_reason="stop" -> stop_reason="end_turn".
	upstreamEnd := makeUpstreamSSE(
		`{"id":"chatcmpl-end","model":"deepseek-v4-pro","choices":[{"index":0,"delta":{"content":"Done."},"finish_reason":"stop"}]}`,
	)
	recEnd := httptest.NewRecorder()
	StreamMessagesSSE(context.Background(), upstreamEnd, recEnd, recEnd, "deepseek-v4-pro", time.Now(), 5*time.Second)
	eventsEnd := parseTypedSSE(t, recEnd.Body.String())
	foundEndTurn := false
	for _, ev := range eventsEnd {
		if ev.Event == "message_delta" {
			if ev.Data["delta"].(map[string]any)["stop_reason"] == "end_turn" {
				foundEndTurn = true
			}
		}
	}
	if !foundEndTurn {
		t.Fatalf("expected stop_reason=end_turn for finish_reason=stop, body=%s", recEnd.Body.String())
	}
}

func TestStreamMessagesSSE_UpstreamErrorEvent(t *testing.T) {
	upstream := makeUpstreamSSE(
		`{"error":{"message":"upstream exploded"}}`,
	)
	rec := httptest.NewRecorder()
	res := StreamMessagesSSE(context.Background(), upstream, rec, rec, "deepseek-v4-pro", time.Now(), 5*time.Second)
	if res.UpstreamErr == nil {
		t.Fatalf("expected UpstreamErr on error chunk")
	}
	events := parseTypedSSE(t, rec.Body.String())
	if len(events) != 1 || events[0].Event != "error" {
		t.Fatalf("expected single error SSE event, got %#v", events)
	}
}

func TestAggregateMessagesNonStream(t *testing.T) {
	upstream := makeUpstreamSSE(
		`{"id":"cmpl_77","model":"deepseek-v4-pro","choices":[{"index":0,"delta":{"reasoning_content":"Step by step"},"finish_reason":null}]}`,
		`{"id":"cmpl_77","model":"deepseek-v4-pro","choices":[{"index":0,"delta":{"content":"Answer text"},"finish_reason":null}]}`,
		`{"id":"cmpl_77","model":"deepseek-v4-pro","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"toolu_77","type":"function","function":{"name":"calc","arguments":"{\"x\":42}"}}]},"finish_reason":"tool_calls"}]}`,
		`{"id":"cmpl_77","model":"deepseek-v4-pro","choices":[],"usage":{"prompt_tokens":200,"completion_tokens":50,"total_tokens":250,"prompt_cache_hit_tokens":60,"prompt_cache_write_tokens":10}}`,
	)

	obj, res := AggregateMessagesNonStream(context.Background(), upstream, "deepseek-v4-pro", time.Now(), 5*time.Second)
	if res.UpstreamErr != nil || !res.Emitted {
		t.Fatalf("unexpected StreamResult: %+v", res)
	}
	if obj["id"] != "msg_cmpl_77" || obj["type"] != "message" || obj["role"] != "assistant" {
		t.Fatalf("unexpected message envelope: %#v", obj)
	}
	if obj["stop_reason"] != "tool_use" {
		t.Fatalf("expected stop_reason=tool_use, got %v", obj["stop_reason"])
	}
	content := obj["content"].([]any)
	if len(content) != 3 {
		t.Fatalf("expected 3 content blocks (thinking, text, tool_use), got %#v", content)
	}
	if content[0].(map[string]any)["type"] != "thinking" || content[0].(map[string]any)["thinking"] != "Step by step" {
		t.Fatalf("unexpected thinking block: %#v", content[0])
	}
	if content[1].(map[string]any)["type"] != "text" || content[1].(map[string]any)["text"] != "Answer text" {
		t.Fatalf("unexpected text block: %#v", content[1])
	}
	tu := content[2].(map[string]any)
	if tu["type"] != "tool_use" || tu["id"] != "toolu_77" || tu["name"] != "calc" {
		t.Fatalf("unexpected tool_use block: %#v", tu)
	}
	inp := tu["input"].(map[string]any)
	if toInt64Strict(inp["x"]) != 42 {
		t.Fatalf("expected parsed tool input x=42, got %#v", inp)
	}
	usage := obj["usage"].(map[string]any)
	// 200 - 60 - 10 = 130
	if toInt64Strict(usage["input_tokens"]) != 130 ||
		toInt64Strict(usage["cache_read_input_tokens"]) != 60 ||
		toInt64Strict(usage["cache_creation_input_tokens"]) != 10 ||
		toInt64Strict(usage["output_tokens"]) != 50 {
		t.Fatalf("unexpected usage: %#v", usage)
	}
}

func TestCountMessagesTokens(t *testing.T) {
	if got := CountMessagesTokens(nil); got != 0 {
		t.Fatalf("expected 0 for nil payload, got %d", got)
	}

	asciiPayload := map[string]any{
		"model":  "claude-sonnet-4",
		"system": "You are helpful.",
		"messages": []any{
			map[string]any{"role": "user", "content": "Hello world, this is a test message for counting tokens."},
		},
	}
	asciiCount := CountMessagesTokens(asciiPayload)
	wantASCII := int64(estimateTokens("You are helpful.") + estimateTokens("Hello world, this is a test message for counting tokens."))
	if asciiCount != wantASCII {
		t.Fatalf("ASCII token count mismatch: got %d, want %d", asciiCount, wantASCII)
	}

	cjkPayload := map[string]any{
		"model":  "claude-sonnet-4",
		"system": "请用中文回答",
		"messages": []any{
			map[string]any{"role": "user", "content": "你好世界，请帮我分析这段代码的性能瓶颈。"},
		},
		"tools": []any{
			map[string]any{
				"name":        "analyze",
				"description": "Analyze code",
				"input_schema": map[string]any{
					"type":       "object",
					"properties": map[string]any{"code": map[string]any{"type": "string"}},
				},
			},
		},
	}
	cjkCount := CountMessagesTokens(cjkPayload)
	// 6 CJK chars in system + 19 CJK chars in user (+ tool definition) must be noticeably larger than naive char/4.
	if cjkCount <= 30 {
		t.Fatalf("expected CJK-aware token count > 30, got %d", cjkCount)
	}
}

type blockingReadCloser struct {
	ch chan struct{}
}

func (b *blockingReadCloser) Read(p []byte) (int, error) {
	<-b.ch
	return 0, io.ErrClosedPipe
}

func (b *blockingReadCloser) Close() error {
	select {
	case <-b.ch:
	default:
		close(b.ch)
	}
	return nil
}

func TestStreamBridgesIdleTimeout(t *testing.T) {
	// Verify StreamResponsesSSE honors idleTimeout.
	rec1 := httptest.NewRecorder()
	res1 := StreamResponsesSSE(context.Background(), &blockingReadCloser{ch: make(chan struct{})}, rec1, rec1, "m", ResponsesMeta{}, time.Now(), 40*time.Millisecond)
	if !errors.Is(res1.UpstreamErr, ErrStreamIdleTimeout) {
		t.Fatalf("expected ErrStreamIdleTimeout for StreamResponsesSSE, got %v", res1.UpstreamErr)
	}

	// Verify StreamMessagesSSE honors idleTimeout.
	rec2 := httptest.NewRecorder()
	res2 := StreamMessagesSSE(context.Background(), &blockingReadCloser{ch: make(chan struct{})}, rec2, rec2, "m", time.Now(), 40*time.Millisecond)
	if !errors.Is(res2.UpstreamErr, ErrStreamIdleTimeout) {
		t.Fatalf("expected ErrStreamIdleTimeout for StreamMessagesSSE, got %v", res2.UpstreamErr)
	}
}
