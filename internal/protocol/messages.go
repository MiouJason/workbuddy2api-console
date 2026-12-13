package protocol

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

func anthropicErrorType(status int) string {
	switch status {
	case 400, 422:
		return "invalid_request_error"
	case 401:
		return "authentication_error"
	case 403:
		return "permission_error"
	case 404:
		return "not_found_error"
	case 429:
		return "rate_limit_error"
	case 503, 529:
		return "overloaded_error"
	default:
		return "api_error"
	}
}

func anthropicText(v any) string {
	if v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case int, int64, int32, float64, float32, bool, json.Number:
		return fmt.Sprint(x)
	default:
		return ""
	}
}

func anthropicMessageID(raw any) string {
	val := anthropicText(raw)
	if val == "" {
		return newPrefixedID("msg_")
	}
	if strings.HasPrefix(val, "msg_") {
		return val
	}
	return "msg_" + val
}

func anthropicStopReason(finishReason string) string {
	switch strings.ToLower(strings.TrimSpace(finishReason)) {
	case "length":
		return "max_tokens"
	case "tool_calls", "function_call":
		return "tool_use"
	case "content_filter", "refusal":
		return "refusal"
	default:
		return "end_turn"
	}
}

func anthropicParseToolInput(v any) map[string]any {
	if v == nil {
		return map[string]any{}
	}
	if m, ok := v.(map[string]any); ok {
		return m
	}
	if s, ok := v.(string); ok {
		if strings.TrimSpace(s) == "" {
			return map[string]any{}
		}
		dec := json.NewDecoder(strings.NewReader(s))
		dec.UseNumber()
		var parsed any
		if err := dec.Decode(&parsed); err != nil {
			return map[string]any{"raw": s}
		}
		if m, ok := parsed.(map[string]any); ok {
			return m
		}
		return map[string]any{"value": parsed}
	}
	return map[string]any{"value": v}
}

func anthropicImagePart(block map[string]any) map[string]any {
	url := ""
	if src, ok := block["source"].(map[string]any); ok && src != nil {
		stype := strings.TrimSpace(stringFromAny(src["type"]))
		switch stype {
		case "base64":
			media := anthropicText(src["media_type"])
			if media == "" {
				media = "image/png"
			}
			data := anthropicText(src["data"])
			if data != "" {
				url = "data:" + media + ";base64," + data
			}
		case "url":
			url = anthropicText(src["url"])
		case "file":
			url = anthropicText(src["file_id"])
			if url == "" {
				url = anthropicText(src["url"])
			}
		}
	}
	return map[string]any{
		"type":      "image_url",
		"image_url": map[string]any{"url": url},
	}
}

func anthropicDocumentText(block map[string]any) string {
	if block == nil {
		return ""
	}
	title := anthropicText(block["title"])
	src, _ := block["source"].(map[string]any)
	stype := strings.TrimSpace(stringFromAny(mapGet(src, "type")))
	body := ""
	switch stype {
	case "text":
		body = anthropicText(mapGet(src, "data"))
	case "content":
		body = anthropicContentToText(mapGet(src, "content"), false)
	case "base64":
		media := anthropicText(mapGet(src, "media_type"))
		if media == "" {
			media = "application/octet-stream"
		}
		body = fmt.Sprintf("[document %s omitted]", media)
	case "url":
		body = anthropicText(mapGet(src, "url"))
	case "file":
		body = anthropicText(mapGet(src, "file_id"))
		if body == "" {
			body = anthropicText(mapGet(src, "url"))
		}
	}
	if title != "" {
		return title + "\n" + body
	}
	return body
}

func anthropicBlockText(block map[string]any) string {
	if block == nil {
		return ""
	}
	if txt, exists := block["text"]; exists {
		return anthropicText(txt)
	}
	if content, exists := block["content"]; exists {
		return anthropicContentToText(content, false)
	}
	return ""
}

func anthropicContentToText(value any, isError bool) string {
	var text string
	switch v := value.(type) {
	case string:
		text = v
	case []any:
		var b strings.Builder
		for _, item := range v {
			im, ok := item.(map[string]any)
			if !ok || im == nil {
				continue
			}
			typ := stringFromAny(im["type"])
			switch typ {
			case "image":
				part := anthropicImagePart(im)
				if imgObj, ok := part["image_url"].(map[string]any); ok {
					b.WriteString(anthropicText(imgObj["url"]))
				}
			case "document":
				b.WriteString(anthropicDocumentText(im))
			default:
				b.WriteString(anthropicBlockText(im))
			}
		}
		text = b.String()
	case map[string]any:
		text = anthropicBlockText(v)
	default:
		text = anthropicText(v)
	}
	if isError {
		return "error: " + text
	}
	return text
}

func anthropicToolResultContent(value any, isError bool) any {
	list, ok := value.([]any)
	if !ok {
		return anthropicContentToText(value, isError)
	}
	parts := make([]any, 0, len(list))
	hasImage := false
	for _, item := range list {
		if s, ok := item.(string); ok {
			parts = append(parts, map[string]any{"type": "text", "text": s})
			continue
		}
		im, ok := item.(map[string]any)
		if !ok || im == nil {
			continue
		}
		typ := stringFromAny(im["type"])
		switch typ {
		case "image":
			part := anthropicImagePart(im)
			url := ""
			if imgObj, ok := part["image_url"].(map[string]any); ok {
				url = anthropicText(imgObj["url"])
			}
			if url != "" {
				hasImage = true
				parts = append(parts, part)
			} else {
				parts = append(parts, map[string]any{"type": "text", "text": "[image omitted: no data]"})
			}
		case "document":
			parts = append(parts, map[string]any{"type": "text", "text": anthropicDocumentText(im)})
		default:
			if t := anthropicBlockText(im); t != "" {
				parts = append(parts, map[string]any{"type": "text", "text": t})
			}
		}
	}
	if !hasImage {
		var b strings.Builder
		for _, p := range parts {
			if pm, ok := p.(map[string]any); ok && pm["type"] == "text" {
				b.WriteString(anthropicText(pm["text"]))
			}
		}
		joined := b.String()
		if isError {
			return "error: " + joined
		}
		return joined
	}
	if isError {
		withErr := make([]any, 0, len(parts)+1)
		withErr = append(withErr, map[string]any{"type": "text", "text": "error:"})
		withErr = append(withErr, parts...)
		return withErr
	}
	return parts
}

func anthropicSystemText(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case []any:
		parts := make([]string, 0, len(v))
		for _, item := range v {
			im, ok := item.(map[string]any)
			if !ok || im == nil {
				continue
			}
			if t := anthropicText(im["text"]); t != "" {
				parts = append(parts, t)
			}
		}
		return strings.Join(parts, "\n")
	default:
		return ""
	}
}

func anthropicToolChoiceToChat(value any) any {
	switch v := value.(type) {
	case string:
		val := strings.ToLower(strings.TrimSpace(v))
		switch val {
		case "auto":
			return "auto"
		case "any", "required":
			return "required"
		case "none":
			return "none"
		default:
			if val != "" {
				return val
			}
			return nil
		}
	case map[string]any:
		typ := strings.ToLower(strings.TrimSpace(stringFromAny(v["type"])))
		switch typ {
		case "auto":
			return "auto"
		case "any":
			return "required"
		case "none":
			return "none"
		case "tool":
			return map[string]any{
				"type":     "function",
				"function": map[string]any{"name": anthropicText(v["name"])},
			}
		}
	}
	return nil
}

func anthropicToolsToChat(rawTools any) (tools []any, skipped []string) {
	list, ok := rawTools.([]any)
	if !ok || len(list) == 0 {
		return nil, nil
	}
	tools = make([]any, 0, len(list))
	for _, rawItem := range list {
		item, ok := rawItem.(map[string]any)
		if !ok || item == nil {
			continue
		}
		if fn, ok := item["function"].(map[string]any); ok && fn != nil {
			cp := shallowCopyMap(item)
			cp["function"] = shallowCopyMap(fn)
			tools = append(tools, cp)
			continue
		}
		name := anthropicText(item["name"])
		if name == "" {
			name = anthropicText(item["type"])
		}
		schema := item["input_schema"]
		if schema == nil {
			schema = item["parameters"]
		}
		if schema == nil {
			if name != "" {
				skipped = append(skipped, name)
			}
			continue
		}
		fn := map[string]any{
			"name":       name,
			"parameters": schema,
		}
		if desc, exists := item["description"]; exists && desc != nil {
			fn["description"] = desc
		}
		tools = append(tools, map[string]any{
			"type":     "function",
			"function": fn,
		})
	}
	return tools, skipped
}

func anthropicEffortFromMessages(payload map[string]any) string {
	if payload == nil {
		return ""
	}
	if outCfg, ok := payload["output_config"].(map[string]any); ok && outCfg != nil {
		if effort := strings.TrimSpace(anthropicText(outCfg["effort"])); effort != "" {
			return effort
		}
	}
	thinking, ok := payload["thinking"].(map[string]any)
	if !ok || thinking == nil {
		return ""
	}
	typ := strings.ToLower(strings.TrimSpace(anthropicText(thinking["type"])))
	if typ == "disabled" {
		return "none"
	}
	if typ != "enabled" {
		return ""
	}
	budget := toInt64Strict(thinking["budget_tokens"])
	if budget <= 0 {
		return ""
	}
	switch {
	case budget >= 32000:
		return "xhigh"
	case budget >= 16000:
		return "high"
	case budget >= 8000:
		return "medium"
	default:
		return "low"
	}
}

func anthropicBlocksToMessages(role string, blocks []any) []any {
	var toolCalls []any
	var toolMessages []any
	var contentParts []any
	var texts []string
	var thinkingParts []string
	hasNonText := false

	for _, rawBlock := range blocks {
		block, ok := rawBlock.(map[string]any)
		if !ok || block == nil {
			continue
		}
		typ := strings.TrimSpace(stringFromAny(block["type"]))
		switch typ {
		case "thinking":
			if t := anthropicText(block["thinking"]); t != "" {
				thinkingParts = append(thinkingParts, t)
			}
		case "redacted_thinking":
			continue
		case "tool_use", "server_tool_use":
			toolCalls = append(toolCalls, map[string]any{
				"id":   anthropicText(block["id"]),
				"type": "function",
				"function": map[string]any{
					"name":      anthropicText(block["name"]),
					"arguments": marshalJSONString(block["input"]),
				},
			})
		case "tool_result":
			isErr := false
			if b, ok := block["is_error"].(bool); ok {
				isErr = b
			}
			toolMessages = append(toolMessages, map[string]any{
				"role":         "tool",
				"tool_call_id": anthropicText(block["tool_use_id"]),
				"content":      anthropicToolResultContent(block["content"], isErr),
			})
		case "image":
			part := anthropicImagePart(block)
			imgObj, _ := part["image_url"].(map[string]any)
			if anthropicText(mapGet(imgObj, "url")) == "" {
				continue
			}
			hasNonText = true
			contentParts = append(contentParts, part)
		case "document":
			hasNonText = true
			contentParts = append(contentParts, map[string]any{
				"type": "text",
				"text": anthropicDocumentText(block),
			})
		default:
			t := anthropicBlockText(block)
			texts = append(texts, t)
			contentParts = append(contentParts, map[string]any{
				"type": "text",
				"text": t,
			})
		}
	}

	out := make([]any, 0, len(toolMessages)+1)
	out = append(out, toolMessages...)
	if len(toolCalls) == 0 && len(texts) == 0 && !hasNonText && len(thinkingParts) == 0 {
		return out
	}

	if role == "" {
		role = "user"
	}
	msg := map[string]any{"role": role}
	if len(toolCalls) > 0 {
		msg["tool_calls"] = toolCalls
	}
	if len(thinkingParts) > 0 {
		msg["reasoning_content"] = strings.Join(thinkingParts, "\n")
	}
	if hasNonText {
		msg["content"] = contentParts
	} else if len(texts) > 0 {
		msg["content"] = strings.Join(texts, "")
	} else {
		msg["content"] = ""
	}
	out = append(out, msg)
	return out
}

// MessagesToChat translates an Anthropic Messages API request payload into an
// OpenAI Chat Completions request payload.
func MessagesToChat(payload map[string]any) (chatReq map[string]any, err error) {
	if payload == nil {
		return nil, errors.New("request body must be a JSON object")
	}
	model := strings.TrimSpace(anthropicText(payload["model"]))
	if model == "" {
		return nil, errors.New("model is required")
	}
	messagesIn, ok := payload["messages"].([]any)
	if !ok {
		return nil, errors.New("messages must be a list")
	}
	if len(messagesIn) == 0 {
		return nil, errors.New("messages must not be empty")
	}

	chatReq = map[string]any{
		"model":    model,
		"messages": []any{},
	}
	if temp, exists := payload["temperature"]; exists && temp != nil {
		chatReq["temperature"] = temp
	}
	if topP, exists := payload["top_p"]; exists && topP != nil {
		chatReq["top_p"] = topP
	}
	if mt, exists := payload["max_tokens"]; exists && mt != nil {
		if v := toInt64Strict(mt); v > 0 {
			chatReq["max_tokens"] = v
		} else {
			chatReq["max_tokens"] = mt
		}
	}
	if streamVal, exists := payload["stream"]; exists && streamVal != nil {
		chatReq["stream"] = toBoolValue(streamVal)
	}
	if stops, ok := payload["stop_sequences"].([]any); ok && len(stops) > 0 {
		chatReq["stop"] = stops
	} else if stopsStr, ok := payload["stop_sequences"].([]string); ok && len(stopsStr) > 0 {
		converted := make([]any, len(stopsStr))
		for i, s := range stopsStr {
			converted[i] = s
		}
		chatReq["stop"] = converted
	}
	if md, ok := payload["metadata"].(map[string]any); ok && md != nil {
		if uid, exists := md["user_id"]; exists && uid != nil {
			chatReq["user"] = uid
		}
	}

	tools, skipped := anthropicToolsToChat(payload["tools"])
	if len(tools) > 0 {
		chatReq["tools"] = tools
	}
	if choice := anthropicToolChoiceToChat(payload["tool_choice"]); choice != nil {
		chatReq["tool_choice"] = choice
	}
	if rawChoice, ok := payload["tool_choice"].(map[string]any); ok && rawChoice != nil {
		if disable, ok := rawChoice["disable_parallel_tool_use"].(bool); ok && disable {
			chatReq["parallel_tool_calls"] = false
		}
	}

	if thinking, ok := payload["thinking"].(map[string]any); ok && thinking != nil {
		typ := strings.ToLower(strings.TrimSpace(anthropicText(thinking["type"])))
		if typ == "enabled" || typ == "disabled" {
			chatReq["thinking"] = shallowCopyMap(thinking)
		}
	}
	if effort := anthropicEffortFromMessages(payload); effort != "" {
		chatReq["reasoning_effort"] = effort
	}

	messages := make([]any, 0, len(messagesIn)+1)
	system := anthropicSystemText(payload["system"])
	if len(skipped) > 0 {
		note := "These Anthropic server tools are not available here: " + strings.Join(skipped, ", ") + ". Do not call them."
		if system != "" {
			system = system + "\n" + note
		} else {
			system = note
		}
	}
	if system != "" {
		messages = append(messages, map[string]any{
			"role":    "system",
			"content": system,
		})
	}

	for index, rawItem := range messagesIn {
		item, ok := rawItem.(map[string]any)
		if !ok || item == nil {
			continue
		}
		role := strings.TrimSpace(anthropicText(item["role"]))
		if role == "" {
			role = "user"
		}
		content := item["content"]
		if role == "system" || role == "developer" {
			text := anthropicSystemText(content)
			if text == "" {
				text = anthropicContentToText(content, false)
			}
			if text != "" {
				messages = append(messages, map[string]any{
					"role":    "system",
					"content": text,
				})
			}
			continue
		}
		if role != "user" && role != "assistant" {
			return nil, fmt.Errorf("messages[%d].role %q must be user or assistant; pass a system prompt in the top-level system field", index, role)
		}
		switch c := content.(type) {
		case string:
			messages = append(messages, map[string]any{
				"role":    role,
				"content": c,
			})
		case []any:
			messages = append(messages, anthropicBlocksToMessages(role, c)...)
		default:
			if c != nil {
				if text := anthropicText(c); text != "" {
					messages = append(messages, map[string]any{
						"role":    role,
						"content": text,
					})
				}
			}
		}
	}

	chatReq["messages"] = messages
	return chatReq, nil
}

func anthropicUsage(u map[string]any) map[string]any {
	out := map[string]any{
		"input_tokens":                int64(0),
		"cache_creation_input_tokens": int64(0),
		"cache_read_input_tokens":     int64(0),
		"output_tokens":               int64(0),
	}
	if len(u) == 0 {
		return out
	}

	promptTokens := toInt64Strict(u["prompt_tokens"])
	if promptTokens == 0 {
		promptTokens = toInt64Strict(u["input_tokens"])
	}
	outputTokens := toInt64Strict(u["completion_tokens"])
	if outputTokens == 0 {
		outputTokens = toInt64Strict(u["output_tokens"])
	}

	var cacheRead int64
	if rawCached, exists := u["prompt_cache_hit_tokens"]; exists && rawCached != nil {
		cacheRead = toInt64Strict(rawCached)
	} else {
		cacheRead = int64(bestCachedTokens(u))
	}
	cacheCreation := toInt64Strict(u["prompt_cache_write_tokens"])
	if cacheCreation == 0 {
		cacheCreation = toInt64Strict(u["cache_creation_input_tokens"])
	}

	uncachedInput := promptTokens - cacheRead - cacheCreation
	if uncachedInput < 0 {
		uncachedInput = 0
	}

	out["input_tokens"] = uncachedInput
	out["cache_read_input_tokens"] = cacheRead
	out["cache_creation_input_tokens"] = cacheCreation
	out["output_tokens"] = outputTokens

	if tier, ok := u["service_tier"].(string); ok && tier != "" {
		out["service_tier"] = tier
	}
	return out
}

// StreamMessagesSSE translates an upstream OpenAI Chat Completions SSE stream
// into Anthropic Messages API SSE events.
func StreamMessagesSSE(
	ctx context.Context,
	upstreamBody io.ReadCloser,
	w http.ResponseWriter,
	flusher http.Flusher,
	model string,
	startTime time.Time,
	idleTimeout time.Duration,
) StreamResult {
	var res StreamResult

	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "close")
	h.Set("Access-Control-Allow-Origin", "*")
	w.WriteHeader(http.StatusOK)

	var outBuf bytes.Buffer
	flushOut := func() error {
		if outBuf.Len() == 0 {
			return nil
		}
		_, err := w.Write(outBuf.Bytes())
		outBuf.Reset()
		if err != nil {
			return err
		}
		if flusher != nil {
			flusher.Flush()
		}
		return nil
	}

	writeFrame := func(event string, payload map[string]any) {
		body := make(map[string]any, len(payload)+1)
		for k, v := range payload {
			body[k] = v
		}
		body["type"] = event
		raw, err := EncodeCompactJSON(body, false)
		if err != nil {
			return
		}
		res.Emitted = true
		outBuf.WriteString("event: ")
		outBuf.WriteString(event)
		outBuf.WriteString("\ndata: ")
		outBuf.Write(raw)
		outBuf.WriteString("\n\n")
	}

	started := false
	msgID := ""
	curModel := model
	stopReason := "end_turn"
	hasFinishReason := false
	thinkingOpen := false
	thinkingIdx := -1
	textOpen := false
	textIdx := -1
	nextIdx := 0
	var lastUsage map[string]any
	var streamedText strings.Builder
	var streamedThinking strings.Builder

	type msgToolEntry struct {
		idx    int
		block  int
		id     string
		name   string
		opened bool
	}
	toolsMap := make(map[int]*msgToolEntry)
	var toolOrder []int
	emittedToolUse := false
	leakFilter := NewLeakedToolCallFilter()

	ensureStart := func(chunk map[string]any) {
		if started {
			return
		}
		started = true
		if chunk != nil {
			if idStr := anthropicText(chunk["id"]); idStr != "" {
				msgID = idStr
			}
			if mStr := anthropicText(chunk["model"]); mStr != "" {
				curModel = mStr
			}
		}
		writeFrame("message_start", map[string]any{
			"message": map[string]any{
				"id":            anthropicMessageID(msgID),
				"type":          "message",
				"role":          "assistant",
				"content":       []any{},
				"model":         curModel,
				"stop_reason":   nil,
				"stop_sequence": nil,
				"usage": map[string]any{
					"input_tokens":  int64(0),
					"output_tokens": int64(0),
				},
			},
		})
	}

	closeThinking := func() {
		if thinkingOpen {
			thinkingOpen = false
			writeFrame("content_block_stop", map[string]any{"index": thinkingIdx})
		}
	}

	closeText := func() {
		if textOpen {
			textOpen = false
			writeFrame("content_block_stop", map[string]any{"index": textIdx})
		}
	}

	ensureThinking := func() {
		if !thinkingOpen {
			thinkingIdx = nextIdx
			nextIdx++
			thinkingOpen = true
			writeFrame("content_block_start", map[string]any{
				"index":         thinkingIdx,
				"content_block": map[string]any{"type": "thinking", "thinking": ""},
			})
		}
	}

	ensureText := func() {
		if !textOpen {
			closeThinking()
			textIdx = nextIdx
			nextIdx++
			textOpen = true
			writeFrame("content_block_start", map[string]any{
				"index":         textIdx,
				"content_block": map[string]any{"type": "text", "text": ""},
			})
		}
	}

	releaseActions := func(actions []FilterAction) {
		for _, act := range actions {
			if act.IsCalls {
				closeThinking()
				closeText()
				for _, c := range act.Calls {
					emittedToolUse = true
					blockIdx := nextIdx
					nextIdx++
					id := c.ID
					if id == "" {
						id = newPrefixedID("toolu_")
					}
					args := c.Arguments
					if args == "" {
						args = "{}"
					}
					writeFrame("content_block_start", map[string]any{
						"index": blockIdx,
						"content_block": map[string]any{
							"type":  "tool_use",
							"id":    id,
							"name":  c.Name,
							"input": map[string]any{},
						},
					})
					writeFrame("content_block_delta", map[string]any{
						"index": blockIdx,
						"delta": map[string]any{
							"type":         "input_json_delta",
							"partial_json": args,
						},
					})
					writeFrame("content_block_stop", map[string]any{
						"index": blockIdx,
					})
				}
			} else if act.Text != "" {
				ensureText()
				writeFrame("content_block_delta", map[string]any{
					"index": textIdx,
					"delta": map[string]any{
						"type": "text_delta",
						"text": act.Text,
					},
				})
			}
		}
	}

	guard := newStreamGuard(ctx, upstreamBody, idleTimeout, flushOut)
	defer guard.cleanup()

	br := bufio.NewReaderSize(guard, sseReadBufferSize)

	var readErr error
	var upstreamErrObj map[string]any

	for {
		lineBytes, err := br.ReadBytes('\n')
		if len(lineBytes) > 0 {
			data := stripDataPrefix(string(lineBytes))
			if data == "[DONE]" {
				break
			}
			if data != "" {
				rawObj, jerr := decodeJSONObject([]byte(data))
				if jerr == nil && rawObj != nil {
					if !res.HasFirst {
						res.FirstMS = time.Since(startTime).Milliseconds()
						res.HasFirst = true
					}
					if errMap, _, isErr := extractStreamError(rawObj); isErr {
						upstreamErrObj = errMap
						break
					}
					ensureStart(rawObj)
					if u, ok := rawObj["usage"].(map[string]any); ok && len(u) > 0 {
						if lastUsage == nil || usageTotalTokens(u) >= usageTotalTokens(lastUsage) {
							lastUsage = shallowCopyMap(u)
						}
					}

					cleanedBytes, keep := CleanChunk([]byte(data))
					if keep {
						chunk, cerr := decodeJSONObject(cleanedBytes)
						if cerr != nil || chunk == nil {
							chunk = rawObj
						}
						choices, _ := chunk["choices"].([]any)
						if len(choices) > 0 {
							if choice, ok := choices[0].(map[string]any); ok && choice != nil {
								delta, _ := choice["delta"].(map[string]any)
								if delta != nil {
									if reason, ok := delta["reasoning_content"].(string); ok && reason != "" {
										streamedThinking.WriteString(reason)
										ensureThinking()
										writeFrame("content_block_delta", map[string]any{
											"index": thinkingIdx,
											"delta": map[string]any{
												"type":     "thinking_delta",
												"thinking": reason,
											},
										})
									}
									if text, ok := delta["content"].(string); ok && text != "" {
										streamedText.WriteString(text)
										releaseActions(leakFilter.Feed(text))
									}
									if tcs, ok := delta["tool_calls"].([]any); ok {
										for _, rawCall := range tcs {
											call, ok := rawCall.(map[string]any)
											if !ok || call == nil {
												continue
											}
											idx, hasIdx := toInt(call["index"])
											if !hasIdx {
												idx = 0
											}
											entry, exists := toolsMap[idx]
											if !exists {
												entry = &msgToolEntry{idx: idx, block: -1}
												toolsMap[idx] = entry
												toolOrder = append(toolOrder, idx)
											}
											if idStr := anthropicText(call["id"]); idStr != "" {
												entry.id = idStr
											}
											fn, _ := call["function"].(map[string]any)
											if fnName := anthropicText(mapGet(fn, "name")); fnName != "" {
												entry.name = fnName
											}
											args := ""
											if fnArgs := mapGet(fn, "arguments"); fnArgs != nil {
												args = anthropicText(fnArgs)
											}
											if !entry.opened && (entry.id != "" || entry.name != "" || args != "") {
												closeThinking()
												closeText()
												entry.opened = true
												entry.block = nextIdx
												nextIdx++
												emittedToolUse = true
												if entry.id == "" {
													entry.id = fmt.Sprintf("toolu_%d", idx)
												}
												writeFrame("content_block_start", map[string]any{
													"index": entry.block,
													"content_block": map[string]any{
														"type":  "tool_use",
														"id":    entry.id,
														"name":  entry.name,
														"input": map[string]any{},
													},
												})
											}
											if entry.opened && args != "" {
												writeFrame("content_block_delta", map[string]any{
													"index": entry.block,
													"delta": map[string]any{
														"type":         "input_json_delta",
														"partial_json": args,
													},
												})
											}
										}
									}
								}
								if fr, ok := choice["finish_reason"].(string); ok && fr != "" {
									stopReason = anthropicStopReason(fr)
									hasFinishReason = true
								}
							}
						}
					}
				}
			}
		}
		if err != nil {
			if err != io.EOF {
				readErr = err
			}
			break
		}
	}

	if upstreamErrObj != nil {
		msg := anthropicText(upstreamErrObj["message"])
		if msg == "" {
			msg = "upstream error"
		}
		res.UpstreamErr = errors.New(msg)
		writeFrame("error", map[string]any{
			"error": map[string]any{
				"type":    anthropicErrorType(502),
				"message": msg,
			},
		})
		_ = flushOut()
		res.Usage = lastUsage
		return res
	}

	if readErr != nil {
		if guard.writeErr != nil {
			res.ClientAborted = true
			res.Usage = lastUsage
			return res
		}
		if errors.Is(readErr, context.Canceled) && !guard.timedOut.Load() {
			res.ClientAborted = true
			res.Usage = lastUsage
			return res
		}
		res.UpstreamErr = readErr
		releaseActions(leakFilter.Flush())
		writeFrame("error", map[string]any{
			"error": map[string]any{
				"type":    anthropicErrorType(502),
				"message": fmt.Sprintf("upstream stream aborted: %v", readErr),
			},
		})
		_ = flushOut()
		res.Usage = lastUsage
		return res
	}

	ensureStart(nil)
	releaseActions(leakFilter.Flush())
	closeThinking()
	closeText()
	for _, idx := range toolOrder {
		entry := toolsMap[idx]
		if entry == nil || !entry.opened {
			continue
		}
		writeFrame("content_block_stop", map[string]any{"index": entry.block})
	}

	if emittedToolUse && (!hasFinishReason || stopReason == "end_turn") {
		stopReason = "tool_use"
	}

	if lastUsage == nil || usageTotalTokens(lastUsage) == 0 {
		outTxt := streamedText.String()
		rsTxt := streamedThinking.String()
		if outTxt != "" || rsTxt != "" {
			comp := int64(estimateTokens(outTxt) + estimateTokens(rsTxt))
			promptEst := comp / 2
			if promptEst < 1 {
				promptEst = 1
			}
			lastUsage = map[string]any{
				"prompt_tokens":             promptEst,
				"completion_tokens":         comp,
				"total_tokens":              promptEst + comp,
				"completion_tokens_details": map[string]any{"reasoning_tokens": int64(estimateTokens(rsTxt))},
				"prompt_tokens_details":     map[string]any{"cached_tokens": int64(0)},
			}
		}
	} else {
		NormalizeUsageCacheAliases(lastUsage)
	}

	writeFrame("message_delta", map[string]any{
		"delta": map[string]any{
			"stop_reason":   stopReason,
			"stop_sequence": nil,
		},
		"usage": anthropicUsage(lastUsage),
	})
	writeFrame("message_stop", map[string]any{})

	if err := flushOut(); err != nil {
		res.ClientAborted = true
		res.Usage = lastUsage
		return res
	}
	res.Usage = lastUsage
	return res
}

// AggregateMessagesNonStream collects an upstream Chat Completions SSE stream
// into a non-streaming Anthropic Messages API JSON object.
func AggregateMessagesNonStream(
	ctx context.Context,
	upstreamBody io.ReadCloser,
	model string,
	startTime time.Time,
	idleTimeout time.Duration,
) (map[string]any, StreamResult) {
	chatObj, res := AggregateChatNonStream(ctx, upstreamBody, model, startTime, idleTimeout)
	if chatObj == nil {
		return nil, res
	}

	var msg map[string]any
	finish := ""
	if choices, ok := chatObj["choices"].([]any); ok && len(choices) > 0 {
		if ch, ok := choices[0].(map[string]any); ok && ch != nil {
			if m, ok := ch["message"].(map[string]any); ok && m != nil {
				msg = m
			}
			finish = anthropicText(ch["finish_reason"])
		}
	}

	content := make([]any, 0, 4)
	if reasoning := anthropicText(mapGet(msg, "reasoning_content")); reasoning != "" {
		content = append(content, map[string]any{
			"type":     "thinking",
			"thinking": reasoning,
		})
	}
	var text string
	switch c := mapGet(msg, "content").(type) {
	case []any:
		var b strings.Builder
		for _, part := range c {
			if pm, ok := part.(map[string]any); ok {
				b.WriteString(anthropicBlockText(pm))
			}
		}
		text = b.String()
	default:
		text = anthropicText(c)
	}
	if text != "" {
		content = append(content, map[string]any{
			"type": "text",
			"text": text,
		})
	}
	if tcs, ok := mapGet(msg, "tool_calls").([]any); ok {
		for _, rawCall := range tcs {
			call, ok := rawCall.(map[string]any)
			if !ok || call == nil {
				continue
			}
			fn, _ := call["function"].(map[string]any)
			id := anthropicText(call["id"])
			if id == "" {
				id = newPrefixedID("toolu_")
			}
			content = append(content, map[string]any{
				"type":  "tool_use",
				"id":    id,
				"name":  anthropicText(mapGet(fn, "name")),
				"input": anthropicParseToolInput(mapGet(fn, "arguments")),
			})
		}
	}

	respModel := anthropicText(chatObj["model"])
	if respModel == "" {
		respModel = model
	}
	usage, _ := chatObj["usage"].(map[string]any)

	out := map[string]any{
		"id":            anthropicMessageID(chatObj["id"]),
		"type":          "message",
		"role":          "assistant",
		"model":         respModel,
		"content":       content,
		"stop_reason":   anthropicStopReason(finish),
		"stop_sequence": nil,
		"usage":         anthropicUsage(usage),
	}
	return out, res
}

// CountMessagesTokens estimates input tokens for an Anthropic Messages payload
// using the CJK-aware estimator matching wb_proxy.py estimate_tokens.
func CountMessagesTokens(payload map[string]any) int64 {
	if payload == nil {
		return 0
	}

	var total int64
	addValue := func(v any) {
		if v == nil {
			return
		}
		var text string
		if s, ok := v.(string); ok {
			text = s
		} else {
			text = marshalJSONString(v)
		}
		if text != "" {
			total += int64(estimateTokens(text))
		}
	}

	if chat, err := MessagesToChat(payload); err == nil {
		if msgs, ok := chat["messages"].([]any); ok {
			for _, rawMsg := range msgs {
				msg, ok := rawMsg.(map[string]any)
				if !ok || msg == nil {
					continue
				}
				addValue(msg["content"])
				if rc, ok := msg["reasoning_content"].(string); ok && rc != "" {
					addValue(rc)
				}
				if tcs, ok := msg["tool_calls"].([]any); ok {
					for _, rawCall := range tcs {
						if call, ok := rawCall.(map[string]any); ok && call != nil {
							addValue(call)
						}
					}
				}
			}
		}
		if tools, ok := chat["tools"].([]any); ok {
			for _, tool := range tools {
				addValue(tool)
			}
		}
		return total
	}

	// Fallback for partial payloads (e.g. missing model) so token counting still works.
	if sys := anthropicSystemText(payload["system"]); sys != "" {
		addValue(sys)
	}
	if msgs, ok := payload["messages"].([]any); ok {
		for _, m := range msgs {
			addValue(m)
		}
	}
	if tools, ok := payload["tools"].([]any); ok {
		for _, tool := range tools {
			addValue(tool)
		}
	}
	return total
}
