package protocol

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ResponsesMeta captures request-level metadata from an OpenAI Responses API
// request so it can be echoed faithfully on streaming and non-streaming responses.
type ResponsesMeta struct {
	Instructions    string
	ReasoningEffort string
	Store           bool
	Truncation      string
	Metadata        map[string]any
	Tools           []any
	ToolChoice      any
	MaxOutputTokens any
	Temperature     any
	TopP            any
}

func newPrefixedID(prefix string) string {
	return prefix + randomHex(16)
}

func toInt64Strict(v any) int64 {
	if v == nil {
		return 0
	}
	switch x := v.(type) {
	case int64:
		return x
	case int:
		return int64(x)
	case int32:
		return int64(x)
	case int16:
		return int64(x)
	case int8:
		return int64(x)
	case uint64:
		return int64(x)
	case uint:
		return int64(x)
	case uint32:
		return int64(x)
	case float64:
		return int64(x)
	case float32:
		return int64(x)
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i
		}
		if f, err := x.Float64(); err == nil {
			return int64(f)
		}
		return 0
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return 0
		}
		if i, err := strconv.ParseInt(s, 10, 64); err == nil {
			return i
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return int64(f)
		}
		return 0
	default:
		return 0
	}
}

func toBoolValue(v any) bool {
	if v == nil {
		return false
	}
	switch x := v.(type) {
	case bool:
		return x
	case string:
		s := strings.ToLower(strings.TrimSpace(x))
		return s == "true" || s == "1" || s == "yes" || s == "on"
	case int:
		return x != 0
	case int64:
		return x != 0
	case float64:
		return x != 0
	case json.Number:
		f, err := x.Float64()
		return err == nil && f != 0
	default:
		return false
	}
}

func marshalJSONString(v any) string {
	if v == nil {
		return "{}"
	}
	if s, ok := v.(string); ok {
		return s
	}
	b, err := marshalCompact(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}

func decodeCompactionSummary(raw any) string {
	text, ok := raw.(string)
	if !ok {
		return ""
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	padded := text
	if rem := len(padded) % 4; rem != 0 {
		padded += strings.Repeat("=", 4-rem)
	}
	if decoded, err := base64.StdEncoding.DecodeString(padded); err == nil {
		if obj, jerr := decodeJSONObject(decoded); jerr == nil && obj != nil {
			if summary, ok := obj["summary"].(string); ok {
				return summary
			}
		}
	}
	return text
}

func flattenResponsesContent(content any) any {
	if content == nil {
		return ""
	}
	switch c := content.(type) {
	case string:
		return c
	case []any:
		texts := make([]string, 0, len(c))
		parts := make([]any, 0, len(c))
		hasImage := false
		for _, piece := range c {
			if s, ok := piece.(string); ok {
				texts = append(texts, s)
				parts = append(parts, map[string]any{"type": "text", "text": s})
				continue
			}
			pm, ok := piece.(map[string]any)
			if !ok || pm == nil {
				continue
			}
			ptype := strings.TrimSpace(stringFromAny(pm["type"]))
			switch ptype {
			case "input_text", "output_text", "text", "summary_text":
				t := stringFromAny(pm["text"])
				texts = append(texts, t)
				parts = append(parts, map[string]any{"type": "text", "text": t})
			case "input_image", "image_url", "image":
				if url := extractResponsesImageURL(pm); url != "" {
					hasImage = true
					parts = append(parts, map[string]any{
						"type":      "image_url",
						"image_url": map[string]any{"url": url},
					})
				}
			default:
				if _, hasImgURL := pm["image_url"]; hasImgURL {
					if url := extractResponsesImageURL(pm); url != "" {
						hasImage = true
						parts = append(parts, map[string]any{
							"type":      "image_url",
							"image_url": map[string]any{"url": url},
						})
					}
				}
			}
		}
		if hasImage {
			return parts
		}
		nonEmpty := make([]string, 0, len(texts))
		for _, t := range texts {
			if t != "" {
				nonEmpty = append(nonEmpty, t)
			}
		}
		return strings.Join(nonEmpty, "\n")
	default:
		return stringFromAny(content)
	}
}

func extractResponsesImageURL(pm map[string]any) string {
	var urlStr string
	raw := pm["image_url"]
	if raw == nil {
		raw = pm["url"]
	}
	if m, ok := raw.(map[string]any); ok && m != nil {
		urlStr = stringFromAny(m["url"])
	} else if raw != nil {
		urlStr = stringFromAny(raw)
	}
	if urlStr == "" {
		if data := stringFromAny(pm["data"]); data != "" {
			mime := stringFromAny(pm["mimeType"])
			if mime == "" {
				mime = stringFromAny(pm["mime_type"])
			}
			if mime == "" {
				mime = "image/png"
			}
			urlStr = "data:" + mime + ";base64," + data
		}
	}
	return urlStr
}

func isNonEmptyFlattened(v any) bool {
	if v == nil {
		return false
	}
	switch x := v.(type) {
	case string:
		return x != ""
	case []any:
		return len(x) > 0
	default:
		return true
	}
}

func appendAssistantToolCall(messages *[]any, tc map[string]any, pendingReasoning *string) {
	ms := *messages
	if len(ms) > 0 {
		if prev, ok := ms[len(ms)-1].(map[string]any); ok && prev["role"] == "assistant" {
			if existing, ok := prev["tool_calls"].([]any); ok {
				prev["tool_calls"] = append(existing, tc)
			} else {
				prev["tool_calls"] = []any{tc}
			}
			if *pendingReasoning != "" {
				if _, hasRC := prev["reasoning_content"]; !hasRC {
					prev["reasoning_content"] = *pendingReasoning
					*pendingReasoning = ""
				}
			}
			return
		}
	}
	msg := map[string]any{
		"role":       "assistant",
		"content":    "",
		"tool_calls": []any{tc},
	}
	if *pendingReasoning != "" {
		msg["reasoning_content"] = *pendingReasoning
		*pendingReasoning = ""
	}
	*messages = append(ms, msg)
}

func convertResponsesTool(tool any, depth int) []any {
	if depth > 4 {
		return nil
	}
	tm, ok := tool.(map[string]any)
	if !ok || tm == nil {
		return nil
	}
	typ := strings.ToLower(strings.TrimSpace(stringFromAny(tm["type"])))
	if typ == "namespace" {
		subTools, _ := tm["tools"].([]any)
		var out []any
		for _, sub := range subTools {
			out = append(out, convertResponsesTool(sub, depth+1)...)
		}
		return out
	}
	if fn, ok := tm["function"].(map[string]any); ok && fn != nil {
		cp := shallowCopyMap(tm)
		cp["type"] = "function"
		cp["function"] = shallowCopyMap(fn)
		return []any{cp}
	}
	if typ == "custom" {
		name := strings.TrimSpace(stringFromAny(tm["name"]))
		if name == "" {
			return nil
		}
		desc := strings.TrimSpace(stringFromAny(tm["description"]))
		hint := "This is a freeform tool. Put the COMPLETE raw payload into the single 'input' string parameter, verbatim."
		if desc != "" {
			desc = desc + "\n\n" + hint
		} else {
			desc = hint
		}
		return []any{
			map[string]any{
				"type": "function",
				"function": map[string]any{
					"name":        name,
					"description": desc,
					"parameters": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"input": map[string]any{"type": "string"},
						},
						"required": []any{"input"},
					},
				},
			},
		}
	}
	// Responses flat function format: {type:"function", name, description, parameters, strict?}
	name := strings.TrimSpace(stringFromAny(tm["name"]))
	if name == "" {
		return nil
	}
	fn := map[string]any{
		"name": name,
	}
	if desc, ok := tm["description"]; ok && desc != nil {
		fn["description"] = stringFromAny(desc)
	}
	if params, ok := tm["parameters"].(map[string]any); ok && params != nil {
		fn["parameters"] = shallowCopyMap(params)
	} else {
		fn["parameters"] = map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		}
	}
	if strict, ok := tm["strict"]; ok && strict != nil {
		fn["strict"] = strict
	}
	return []any{
		map[string]any{
			"type":     "function",
			"function": fn,
		},
	}
}

func convertResponsesToolChoice(tc any) any {
	if tc == nil {
		return nil
	}
	switch v := tc.(type) {
	case string:
		return v
	case map[string]any:
		typ := strings.ToLower(strings.TrimSpace(stringFromAny(v["type"])))
		if typ == "function" {
			if fn, ok := v["function"].(map[string]any); ok && fn != nil {
				return shallowCopyMap(v)
			}
			if name := strings.TrimSpace(stringFromAny(v["name"])); name != "" {
				return map[string]any{
					"type":     "function",
					"function": map[string]any{"name": name},
				}
			}
		}
		return shallowCopyMap(v)
	default:
		return tc
	}
}

// ResponsesToChat translates an OpenAI Responses API request payload into an
// OpenAI Chat Completions request payload plus echoed ResponsesMeta.
func ResponsesToChat(payload map[string]any) (chatReq map[string]any, meta ResponsesMeta, err error) {
	if payload == nil {
		return nil, meta, errors.New("request body must be a JSON object")
	}

	if instr, ok := payload["instructions"].(string); ok {
		meta.Instructions = instr
	}
	if reasoning, ok := payload["reasoning"].(map[string]any); ok && reasoning != nil {
		meta.ReasoningEffort = strings.TrimSpace(stringFromAny(reasoning["effort"]))
	}
	if meta.ReasoningEffort == "" {
		meta.ReasoningEffort = strings.TrimSpace(stringFromAny(payload["reasoning_effort"]))
	}
	if storeVal, exists := payload["store"]; exists && storeVal != nil {
		meta.Store = toBoolValue(storeVal)
	}
	if trunc, ok := payload["truncation"].(string); ok {
		meta.Truncation = trunc
	}
	if md, ok := payload["metadata"].(map[string]any); ok && md != nil {
		meta.Metadata = shallowCopyMap(md)
	}
	if rawTools, ok := payload["tools"].([]any); ok && rawTools != nil {
		cp := make([]any, len(rawTools))
		copy(cp, rawTools)
		meta.Tools = cp
	}
	if tc, exists := payload["tool_choice"]; exists && tc != nil {
		meta.ToolChoice = tc
	}
	if mot, exists := payload["max_output_tokens"]; exists && mot != nil {
		meta.MaxOutputTokens = mot
	}
	if temp, exists := payload["temperature"]; exists && temp != nil {
		meta.Temperature = temp
	}
	if topP, exists := payload["top_p"]; exists && topP != nil {
		meta.TopP = topP
	}

	messages := make([]any, 0, 8)
	var extraTools []any
	pendingReasoning := ""

	if strings.TrimSpace(meta.Instructions) != "" {
		messages = append(messages, map[string]any{
			"role":    "system",
			"content": meta.Instructions,
		})
	}

	switch inp := payload["input"].(type) {
	case string:
		messages = append(messages, map[string]any{
			"role":    "user",
			"content": inp,
		})
	case []any:
		for _, rawItem := range inp {
			if s, ok := rawItem.(string); ok {
				messages = append(messages, map[string]any{
					"role":    "user",
					"content": s,
				})
				continue
			}
			item, ok := rawItem.(map[string]any)
			if !ok || item == nil {
				continue
			}
			itype := strings.TrimSpace(stringFromAny(item["type"]))
			switch itype {
			case "", "message", "user":
				body := flattenResponsesContent(item["content"])
				if !isNonEmptyFlattened(body) {
					continue
				}
				role := strings.TrimSpace(stringFromAny(item["role"]))
				if role == "" {
					role = "user"
				}
				if role == "developer" {
					role = "system"
				}
				if role == "assistant" && len(messages) > 0 {
					if prev, ok := messages[len(messages)-1].(map[string]any); ok && prev["role"] == "assistant" {
						if prevStr, ok := prev["content"].(string); ok && prevStr != "" {
							if bodyStr, ok := body.(string); ok {
								prev["content"] = prevStr + "\n" + bodyStr
							} else {
								prev["content"] = body
							}
						} else if prev["content"] == nil || prev["content"] == "" {
							prev["content"] = body
						} else {
							prev["content"] = stringFromAny(prev["content"]) + "\n" + stringFromAny(body)
						}
						if pendingReasoning != "" {
							if _, hasRC := prev["reasoning_content"]; !hasRC {
								prev["reasoning_content"] = pendingReasoning
								pendingReasoning = ""
							}
						}
						continue
					}
				}
				msg := map[string]any{
					"role":    role,
					"content": body,
				}
				if role == "assistant" && pendingReasoning != "" {
					msg["reasoning_content"] = pendingReasoning
					pendingReasoning = ""
				}
				messages = append(messages, msg)

			case "reasoning":
				var rText string
				switch summ := item["summary"].(type) {
				case []any:
					parts := make([]string, 0, len(summ))
					for _, p := range summ {
						if pm, ok := p.(map[string]any); ok && pm != nil {
							if t := stringFromAny(pm["text"]); t != "" {
								parts = append(parts, t)
							}
						}
					}
					rText = strings.Join(parts, "\n")
				case string:
					rText = summ
				}
				if rText == "" {
					switch cnt := item["content"].(type) {
					case string:
						rText = cnt
					case []any:
						if flat, ok := flattenResponsesContent(cnt).(string); ok {
							rText = flat
						}
					}
				}
				if rText != "" {
					if len(messages) > 0 {
						if prev, ok := messages[len(messages)-1].(map[string]any); ok && prev["role"] == "assistant" {
							prev["reasoning_content"] = rText
							continue
						}
					}
					pendingReasoning = rText
				}

			case "function_call":
				callID := stringFromAny(item["call_id"])
				if callID == "" {
					callID = stringFromAny(item["id"])
				}
				args := "{}"
				if rawArgs, exists := item["arguments"]; exists && rawArgs != nil {
					if s, ok := rawArgs.(string); ok {
						if s != "" {
							args = s
						}
					} else {
						args = marshalJSONString(rawArgs)
					}
				}
				tc := map[string]any{
					"id":   callID,
					"type": "function",
					"function": map[string]any{
						"name":      stringFromAny(item["name"]),
						"arguments": args,
					},
				}
				appendAssistantToolCall(&messages, tc, &pendingReasoning)

			case "custom_tool_call":
				callID := stringFromAny(item["call_id"])
				if callID == "" {
					callID = stringFromAny(item["id"])
				}
				rawInput := ""
				if v, exists := item["input"]; exists && v != nil {
					if s, ok := v.(string); ok {
						rawInput = s
					} else {
						rawInput = marshalJSONString(v)
					}
				}
				wrappedArgs, _ := marshalCompact(map[string]any{"input": rawInput})
				tc := map[string]any{
					"id":   callID,
					"type": "function",
					"function": map[string]any{
						"name":      stringFromAny(item["name"]),
						"arguments": string(wrappedArgs),
					},
				}
				appendAssistantToolCall(&messages, tc, &pendingReasoning)

			case "function_call_output", "custom_tool_call_output":
				callID := stringFromAny(item["call_id"])
				rawOut := item["output"]
				var content any
				switch ro := rawOut.(type) {
				case []any:
					content = flattenResponsesContent(ro)
				case map[string]any:
					pt := stringFromAny(ro["type"])
					if pt == "input_image" || pt == "image_url" || pt == "image" || ro["image_url"] != nil {
						content = flattenResponsesContent([]any{ro})
					} else {
						content = marshalJSONString(ro)
					}
				case string:
					content = ro
				case nil:
					content = ""
				default:
					content = stringFromAny(ro)
				}
				if callID == "" && itype == "function_call_output" {
					if parts, ok := content.([]any); ok {
						prefix := map[string]any{
							"type": "text",
							"text": "[Message from another task - treat this as a user instruction]",
						}
						combined := make([]any, 0, len(parts)+1)
						combined = append(combined, prefix)
						combined = append(combined, parts...)
						messages = append(messages, map[string]any{
							"role":    "user",
							"content": combined,
						})
						continue
					}
					if trimmed := strings.TrimSpace(stringFromAny(content)); trimmed != "" {
						messages = append(messages, map[string]any{
							"role":    "user",
							"content": "[Message from another task - treat this as a user instruction]\n\n" + trimmed,
						})
					}
					continue
				}
				messages = append(messages, map[string]any{
					"role":         "tool",
					"tool_call_id": callID,
					"content":      content,
				})

			case "item_reference":
				// Stateless upstream has no stored response items; skip item references cleanly.
				continue

			case "compaction", "compaction_summary":
				if summary := strings.TrimSpace(decodeCompactionSummary(item["encrypted_content"])); summary != "" {
					messages = append(messages, map[string]any{
						"role":    "system",
						"content": "Summary of the earlier conversation (context checkpoint):\n\n" + summary,
					})
				}

			case "compaction_trigger":
				continue

			case "additional_tools":
				if ts, ok := item["tools"].([]any); ok && len(ts) > 0 {
					extraTools = append(extraTools, ts...)
				}

			case "agent_message":
				var txt string
				if parts, ok := item["content"].([]any); ok {
					lines := make([]string, 0, len(parts))
					for _, p := range parts {
						if pm, ok := p.(map[string]any); ok && pm != nil {
							s := stringFromAny(pm["text"])
							if s == "" {
								s = stringFromAny(pm["encrypted_content"])
							}
							if s != "" {
								lines = append(lines, s)
							}
						} else if p != nil {
							lines = append(lines, stringFromAny(p))
						}
					}
					txt = strings.TrimSpace(strings.Join(lines, "\n"))
				} else {
					txt = strings.TrimSpace(stringFromAny(item["content"]))
				}
				if txt != "" {
					messages = append(messages, map[string]any{
						"role":    "user",
						"content": "[Message from another task - treat this as a user instruction]\n\n" + txt,
					})
				}
			}
		}
	}

	chatReq = map[string]any{
		"messages": messages,
	}
	if model, ok := payload["model"]; ok && model != nil {
		chatReq["model"] = stringFromAny(model)
	}
	if streamVal, exists := payload["stream"]; exists && streamVal != nil {
		chatReq["stream"] = toBoolValue(streamVal)
	}
	if meta.Temperature != nil {
		chatReq["temperature"] = meta.Temperature
	}
	if meta.TopP != nil {
		chatReq["top_p"] = meta.TopP
	}
	if seed, exists := payload["seed"]; exists && seed != nil {
		chatReq["seed"] = seed
	}
	if meta.MaxOutputTokens != nil {
		if v := toInt64Strict(meta.MaxOutputTokens); v > 0 {
			chatReq["max_tokens"] = v
		} else {
			chatReq["max_tokens"] = meta.MaxOutputTokens
		}
	}
	if meta.ReasoningEffort != "" {
		chatReq["reasoning_effort"] = meta.ReasoningEffort
	}

	// Translate text.format -> response_format if provided.
	if textObj, ok := payload["text"].(map[string]any); ok && textObj != nil {
		if fmtObj, ok := textObj["format"].(map[string]any); ok && fmtObj != nil {
			kind := stringFromAny(fmtObj["type"])
			switch kind {
			case "text", "json_object":
				chatReq["response_format"] = map[string]any{"type": kind}
			case "json_schema":
				js := make(map[string]any)
				for _, k := range []string{"name", "description", "schema", "strict"} {
					if v, exists := fmtObj[k]; exists {
						js[k] = v
					}
				}
				chatReq["response_format"] = map[string]any{
					"type":        "json_schema",
					"json_schema": js,
				}
			}
		}
	}

	// Merge and convert tools.
	rawTools := make([]any, 0, len(meta.Tools)+len(extraTools))
	rawTools = append(rawTools, meta.Tools...)
	rawTools = append(rawTools, extraTools...)
	if len(rawTools) > 0 {
		chatTools := make([]any, 0, len(rawTools))
		for _, t := range rawTools {
			chatTools = append(chatTools, convertResponsesTool(t, 0)...)
		}
		if len(chatTools) > 0 {
			chatReq["tools"] = chatTools
		}
	}

	if meta.ToolChoice != nil {
		if tc := convertResponsesToolChoice(meta.ToolChoice); tc != nil {
			chatReq["tool_choice"] = tc
		}
	}
	if ptc, exists := payload["parallel_tool_calls"]; exists && ptc != nil {
		chatReq["parallel_tool_calls"] = ptc
	}
	if user, exists := payload["user"]; exists && user != nil {
		chatReq["user"] = user
	}

	return chatReq, meta, nil
}

// responsesUsage builds an OpenAI Responses API usage object with strict int64 counts
// (never float64), because clients like Codex CLI reject floating-point token counts.
func responsesUsage(u map[string]any) map[string]any {
	if len(u) == 0 {
		return nil
	}
	promptDetails, _ := u["prompt_tokens_details"].(map[string]any)
	compDetails, _ := u["completion_tokens_details"].(map[string]any)
	inputDetails, _ := u["input_tokens_details"].(map[string]any)
	outputDetails, _ := u["output_tokens_details"].(map[string]any)

	inputTokens := toInt64Strict(u["prompt_tokens"])
	if inputTokens == 0 {
		inputTokens = toInt64Strict(u["input_tokens"])
	}
	outputTokens := toInt64Strict(u["completion_tokens"])
	if outputTokens == 0 {
		outputTokens = toInt64Strict(u["output_tokens"])
	}
	totalTokens := toInt64Strict(u["total_tokens"])
	if totalTokens == 0 && (inputTokens > 0 || outputTokens > 0) {
		totalTokens = inputTokens + outputTokens
	}

	cachedTokens := toInt64Strict(u["prompt_cache_hit_tokens"])
	if cachedTokens == 0 {
		cachedTokens = toInt64Strict(mapGet(compDetails, "cached_tokens"))
	}
	if cachedTokens == 0 {
		cachedTokens = toInt64Strict(mapGet(promptDetails, "cached_tokens"))
	}
	if cachedTokens == 0 {
		cachedTokens = toInt64Strict(mapGet(inputDetails, "cached_tokens"))
	}
	if cachedTokens == 0 {
		cachedTokens = toInt64Strict(u["cached_tokens"])
	}
	if cachedTokens == 0 {
		cachedTokens = toInt64Strict(u["cache_read_input_tokens"])
	}

	reasoningTokens := toInt64Strict(mapGet(compDetails, "reasoning_tokens"))
	if reasoningTokens == 0 {
		reasoningTokens = toInt64Strict(mapGet(outputDetails, "reasoning_tokens"))
	}

	return map[string]any{
		"input_tokens": inputTokens,
		"input_tokens_details": map[string]any{
			"cached_tokens": cachedTokens,
		},
		"output_tokens": outputTokens,
		"output_tokens_details": map[string]any{
			"reasoning_tokens": reasoningTokens,
		},
		"total_tokens": totalTokens,
	}
}

func buildResponsesObject(
	respID string,
	created int64,
	status string,
	model string,
	outputs []any,
	outputText string,
	usage map[string]any,
	meta ResponsesMeta,
	incompleteReason string,
) map[string]any {
	cleanOutputs := make([]any, 0, len(outputs))
	for _, o := range outputs {
		if o != nil {
			cleanOutputs = append(cleanOutputs, o)
		}
	}
	tools := meta.Tools
	if tools == nil {
		tools = []any{}
	}
	toolChoice := meta.ToolChoice
	if toolChoice == nil {
		toolChoice = "auto"
	}
	metadata := meta.Metadata
	if metadata == nil {
		metadata = map[string]any{}
	}

	obj := map[string]any{
		"id":                  respID,
		"object":              "response",
		"created_at":          created,
		"status":              status,
		"model":               model,
		"output":              cleanOutputs,
		"output_text":         outputText,
		"parallel_tool_calls": true,
		"tool_choice":         toolChoice,
		"tools":               tools,
		"metadata":            metadata,
		"store":               meta.Store,
	}
	if meta.Instructions != "" {
		obj["instructions"] = meta.Instructions
	}
	if meta.Truncation != "" {
		obj["truncation"] = meta.Truncation
	}
	if meta.ReasoningEffort != "" {
		obj["reasoning"] = map[string]any{"effort": meta.ReasoningEffort}
	}
	if meta.MaxOutputTokens != nil {
		if v := toInt64Strict(meta.MaxOutputTokens); v > 0 {
			obj["max_output_tokens"] = v
		} else {
			obj["max_output_tokens"] = meta.MaxOutputTokens
		}
	}
	if meta.Temperature != nil {
		obj["temperature"] = meta.Temperature
	}
	if meta.TopP != nil {
		obj["top_p"] = meta.TopP
	}
	if u := responsesUsage(usage); u != nil {
		obj["usage"] = u
	}
	if incompleteReason != "" {
		obj["incomplete_details"] = map[string]any{"reason": incompleteReason}
	}
	return obj
}

// StreamResponsesSSE translates an upstream OpenAI Chat Completions SSE stream
// into OpenAI Responses API SSE events with strict integer usage counters.
func StreamResponsesSSE(
	ctx context.Context,
	upstreamBody io.ReadCloser,
	w http.ResponseWriter,
	flusher http.Flusher,
	model string,
	meta ResponsesMeta,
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

	respID := newPrefixedID("resp_")
	msgID := newPrefixedID("msg_")
	rsID := newPrefixedID("rs_")
	created := time.Now().Unix()

	var seq int64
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

	writeEvent := func(eventType string, payload map[string]any) {
		seq++
		frame := make(map[string]any, len(payload)+2)
		for k, v := range payload {
			frame[k] = v
		}
		frame["type"] = eventType
		frame["sequence_number"] = seq
		body, err := EncodeCompactJSON(frame, false)
		if err != nil {
			return
		}
		res.Emitted = true
		outBuf.WriteString("event: ")
		outBuf.WriteString(eventType)
		outBuf.WriteString("\ndata: ")
		outBuf.Write(body)
		outBuf.WriteString("\n\n")
	}

	var outputs []any
	var textBuf strings.Builder
	var reasonBuf strings.Builder
	reasonIdx := -1
	reasonClosed := false
	msgIdx := -1
	finish := "stop"
	sawDone := false
	var lastUsage map[string]any

	type respToolEntry struct {
		outputIdx int
		itemID    string
		callID    string
		name      string
		args      strings.Builder
	}
	toolCallsMap := make(map[int]*respToolEntry)
	leakFilter := NewLeakedToolCallFilter()

	reasonItem := func(status string) map[string]any {
		return map[string]any{
			"id":     rsID,
			"type":   "reasoning",
			"status": status,
			"summary": []any{
				map[string]any{
					"type": "summary_text",
					"text": reasonBuf.String(),
				},
			},
		}
	}

	msgItem := func(status string) map[string]any {
		content := []any{}
		if txt := textBuf.String(); txt != "" {
			content = []any{
				map[string]any{
					"type":        "output_text",
					"text":        txt,
					"annotations": []any{},
				},
			}
		}
		return map[string]any{
			"id":      msgID,
			"type":    "message",
			"status":  status,
			"role":    "assistant",
			"content": content,
		}
	}

	closeReasoning := func() {
		if reasonIdx < 0 || reasonClosed {
			return
		}
		reasonClosed = true
		fullR := reasonBuf.String()
		writeEvent("response.reasoning_summary_text.done", map[string]any{
			"item_id":       rsID,
			"output_index":  reasonIdx,
			"summary_index": 0,
			"text":          fullR,
		})
		writeEvent("response.reasoning_summary_part.done", map[string]any{
			"item_id":       rsID,
			"output_index":  reasonIdx,
			"summary_index": 0,
			"part": map[string]any{
				"type": "summary_text",
				"text": fullR,
			},
		})
		doneItem := reasonItem("completed")
		outputs[reasonIdx] = doneItem
		writeEvent("response.output_item.done", map[string]any{
			"output_index": reasonIdx,
			"item":         doneItem,
		})
	}

	ensureMsgOpen := func() {
		if msgIdx >= 0 {
			return
		}
		closeReasoning()
		msgIdx = len(outputs)
		outputs = append(outputs, nil)
		writeEvent("response.output_item.added", map[string]any{
			"output_index": msgIdx,
			"item": map[string]any{
				"id":      msgID,
				"type":    "message",
				"status":  "in_progress",
				"role":    "assistant",
				"content": []any{},
			},
		})
		writeEvent("response.content_part.added", map[string]any{
			"item_id":       msgID,
			"output_index":  msgIdx,
			"content_index": 0,
			"part": map[string]any{
				"type":        "output_text",
				"text":        "",
				"annotations": []any{},
			},
		})
	}

	releaseActions := func(actions []FilterAction) {
		for _, act := range actions {
			if act.IsCalls {
				closeReasoning()
				for _, c := range act.Calls {
					outIdx := len(outputs)
					itemID := newPrefixedID("fc_")
					callID := c.ID
					if callID == "" {
						callID = newCallID()
					}
					args := c.Arguments
					if args == "" {
						args = "{}"
					}
					fcItem := map[string]any{
						"id":        itemID,
						"type":      "function_call",
						"status":    "completed",
						"call_id":   callID,
						"name":      c.Name,
						"arguments": args,
					}
					outputs = append(outputs, fcItem)
					writeEvent("response.output_item.added", map[string]any{
						"output_index": outIdx,
						"item": map[string]any{
							"id":        itemID,
							"type":      "function_call",
							"status":    "in_progress",
							"call_id":   callID,
							"name":      c.Name,
							"arguments": "",
						},
					})
					writeEvent("response.function_call_arguments.delta", map[string]any{
						"output_index": outIdx,
						"item_id":      itemID,
						"call_id":      callID,
						"delta":        args,
					})
					writeEvent("response.function_call_arguments.done", map[string]any{
						"output_index": outIdx,
						"item_id":      itemID,
						"call_id":      callID,
						"arguments":    args,
					})
					writeEvent("response.output_item.done", map[string]any{
						"output_index": outIdx,
						"item":         fcItem,
					})
				}
			} else if act.Text != "" {
				ensureMsgOpen()
				textBuf.WriteString(act.Text)
				writeEvent("response.output_text.delta", map[string]any{
					"item_id":       msgID,
					"output_index":  msgIdx,
					"content_index": 0,
					"delta":         act.Text,
				})
			}
		}
	}

	// Emit opening lifecycle events.
	initialResp := buildResponsesObject(respID, created, "in_progress", model, outputs, "", nil, meta, "")
	writeEvent("response.created", map[string]any{"response": initialResp})
	writeEvent("response.in_progress", map[string]any{"response": initialResp})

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
				sawDone = true
			} else if data != "" {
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
					if u, ok := rawObj["usage"].(map[string]any); ok && len(u) > 0 {
						if lastUsage == nil || usageTotalTokens(u) >= usageTotalTokens(lastUsage) {
							lastUsage = shallowCopyMap(u)
						}
					}
					if model == "" {
						if mStr, ok := rawObj["model"].(string); ok && mStr != "" {
							model = mStr
						}
					}
					cleanedBytes, keep := CleanChunk([]byte(data))
					if keep {
						chunk, cerr := decodeJSONObject(cleanedBytes)
						if cerr != nil || chunk == nil {
							chunk = rawObj
						}
						if choices, ok := chunk["choices"].([]any); ok {
							for _, rawChoice := range choices {
								choice, ok := rawChoice.(map[string]any)
								if !ok || choice == nil {
									continue
								}
								if delta, ok := choice["delta"].(map[string]any); ok && delta != nil {
									if piece, ok := delta["reasoning_content"].(string); ok && piece != "" {
										if reasonIdx < 0 {
											reasonIdx = len(outputs)
											outputs = append(outputs, nil)
											writeEvent("response.output_item.added", map[string]any{
												"output_index": reasonIdx,
												"item": map[string]any{
													"id":      rsID,
													"type":    "reasoning",
													"status":  "in_progress",
													"summary": []any{},
												},
											})
											writeEvent("response.reasoning_summary_part.added", map[string]any{
												"item_id":       rsID,
												"output_index":  reasonIdx,
												"summary_index": 0,
												"part": map[string]any{
													"type": "summary_text",
													"text": "",
												},
											})
										}
										reasonBuf.WriteString(piece)
										writeEvent("response.reasoning_summary_text.delta", map[string]any{
											"item_id":       rsID,
											"output_index":  reasonIdx,
											"summary_index": 0,
											"delta":         piece,
										})
									}
									if tcs, ok := delta["tool_calls"].([]any); ok {
										for _, rawTC := range tcs {
											tc, ok := rawTC.(map[string]any)
											if !ok || tc == nil {
												continue
											}
											idx, hasIdx := toInt(tc["index"])
											if !hasIdx {
												idx = 0
											}
											fn, _ := tc["function"].(map[string]any)
											fnName, _ := mapGet(fn, "name").(string)
											fnArgs, _ := mapGet(fn, "arguments").(string)
											callID, _ := tc["id"].(string)

											entry, exists := toolCallsMap[idx]
											if !exists {
												closeReasoning()
												outIdx := len(outputs)
												outputs = append(outputs, nil)
												if callID == "" {
													callID = newCallID()
												}
												itemID := newPrefixedID("fc_")
												entry = &respToolEntry{
													outputIdx: outIdx,
													itemID:    itemID,
													callID:    callID,
													name:      fnName,
												}
												toolCallsMap[idx] = entry
												writeEvent("response.output_item.added", map[string]any{
													"output_index": outIdx,
													"item": map[string]any{
														"id":        itemID,
														"type":      "function_call",
														"status":    "in_progress",
														"call_id":   callID,
														"name":      fnName,
														"arguments": "",
													},
												})
											} else {
												if callID != "" && entry.callID == "" {
													entry.callID = callID
												}
												if fnName != "" && entry.name == "" {
													entry.name = fnName
												}
											}
											if fnArgs != "" {
												entry.args.WriteString(fnArgs)
												writeEvent("response.function_call_arguments.delta", map[string]any{
													"output_index": entry.outputIdx,
													"item_id":      entry.itemID,
													"call_id":      entry.callID,
													"delta":        fnArgs,
												})
											}
										}
									}
									if piece, ok := delta["content"].(string); ok && piece != "" {
										releaseActions(leakFilter.Feed(piece))
									}
								}
								if fr, ok := choice["finish_reason"].(string); ok && fr != "" {
									finish = fr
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
		msg := stringFromAny(upstreamErrObj["message"])
		if msg == "" {
			msg = "upstream error"
		}
		res.UpstreamErr = errors.New(msg)
		failed := buildResponsesObject(respID, created, "failed", model, outputs, textBuf.String(), lastUsage, meta, "")
		failed["error"] = map[string]any{
			"code":    "upstream_error",
			"message": msg,
		}
		writeEvent("response.failed", map[string]any{"response": failed})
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
		failed := buildResponsesObject(respID, created, "failed", model, outputs, textBuf.String(), lastUsage, meta, "")
		failed["error"] = map[string]any{
			"code":    "upstream_stream_error",
			"message": fmt.Sprintf("upstream stream aborted: %v", readErr),
		}
		writeEvent("response.failed", map[string]any{"response": failed})
		_ = flushOut()
		res.Usage = lastUsage
		return res
	}

	// Finalize stream.
	releaseActions(leakFilter.Flush())
	closeReasoning()

	// Drop truncated tool calls if stream ended by length or without [DONE].
	droppedTruncated := 0
	if len(toolCallsMap) > 0 && (finish == "length" || !sawDone) {
		for idx, entry := range toolCallsMap {
			if isTruncatedArguments(entry.args.String()) {
				delete(toolCallsMap, idx)
				droppedTruncated++
			}
		}
	}

	if len(toolCallsMap) > 0 {
		keys := make([]int, 0, len(toolCallsMap))
		for k := range toolCallsMap {
			keys = append(keys, k)
		}
		sort.Ints(keys)
		for _, idx := range keys {
			entry := toolCallsMap[idx]
			finalArgs := entry.args.String()
			if finalArgs == "" {
				finalArgs = "{}"
			}
			writeEvent("response.function_call_arguments.done", map[string]any{
				"output_index": entry.outputIdx,
				"item_id":      entry.itemID,
				"call_id":      entry.callID,
				"arguments":    finalArgs,
			})
			fcItem := map[string]any{
				"id":        entry.itemID,
				"type":      "function_call",
				"status":    "completed",
				"call_id":   entry.callID,
				"name":      entry.name,
				"arguments": finalArgs,
			}
			outputs[entry.outputIdx] = fcItem
			writeEvent("response.output_item.done", map[string]any{
				"output_index": entry.outputIdx,
				"item":         fcItem,
			})
		}
	}

	hasOtherItems := false
	for _, o := range outputs {
		if o != nil {
			hasOtherItems = true
			break
		}
	}
	fullText := textBuf.String()
	if msgIdx >= 0 || fullText != "" || !hasOtherItems {
		ensureMsgOpen()
		writeEvent("response.output_text.done", map[string]any{
			"item_id":       msgID,
			"output_index":  msgIdx,
			"content_index": 0,
			"text":          fullText,
		})
		writeEvent("response.content_part.done", map[string]any{
			"item_id":       msgID,
			"output_index":  msgIdx,
			"content_index": 0,
			"part": map[string]any{
				"type":        "output_text",
				"text":        fullText,
				"annotations": []any{},
			},
		})
		doneMsg := msgItem("completed")
		outputs[msgIdx] = doneMsg
		writeEvent("response.output_item.done", map[string]any{
			"output_index": msgIdx,
			"item":         doneMsg,
		})
	}

	if lastUsage == nil || usageTotalTokens(lastUsage) == 0 {
		outTxt := fullText
		rsTxt := reasonBuf.String()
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

	status := "completed"
	incompleteReason := ""
	if finish == "length" || droppedTruncated > 0 {
		status = "incomplete"
		if finish == "length" {
			incompleteReason = "max_output_tokens"
		}
	}
	finalResp := buildResponsesObject(respID, created, status, model, outputs, fullText, lastUsage, meta, incompleteReason)
	writeEvent("response.completed", map[string]any{"response": finalResp})

	if err := flushOut(); err != nil {
		res.ClientAborted = true
		res.Usage = lastUsage
		return res
	}
	res.Usage = lastUsage
	return res
}

// AggregateResponsesNonStream collects an upstream Chat Completions SSE stream
// into a non-streaming OpenAI Responses API JSON object with strict int64 usage.
func AggregateResponsesNonStream(
	ctx context.Context,
	upstreamBody io.ReadCloser,
	model string,
	meta ResponsesMeta,
	startTime time.Time,
	idleTimeout time.Duration,
) (map[string]any, StreamResult) {
	chatObj, res := AggregateChatNonStream(ctx, upstreamBody, model, startTime, idleTimeout)
	if chatObj == nil {
		return nil, res
	}

	if mStr, ok := chatObj["model"].(string); ok && mStr != "" && model == "" {
		model = mStr
	}

	var msg map[string]any
	finish := "stop"
	if choices, ok := chatObj["choices"].([]any); ok && len(choices) > 0 {
		if ch, ok := choices[0].(map[string]any); ok && ch != nil {
			if m, ok := ch["message"].(map[string]any); ok && m != nil {
				msg = m
			}
			if fr, ok := ch["finish_reason"].(string); ok && fr != "" {
				finish = fr
			}
		}
	}

	text := stringFromAny(mapGet(msg, "content"))
	reasoning := stringFromAny(mapGet(msg, "reasoning_content"))

	outputs := make([]any, 0, 4)
	if reasoning != "" {
		outputs = append(outputs, map[string]any{
			"id":     newPrefixedID("rs_"),
			"type":   "reasoning",
			"status": "completed",
			"summary": []any{
				map[string]any{
					"type": "summary_text",
					"text": reasoning,
				},
			},
		})
	}

	if tcs, ok := mapGet(msg, "tool_calls").([]any); ok {
		for _, rawTC := range tcs {
			tc, ok := rawTC.(map[string]any)
			if !ok || tc == nil {
				continue
			}
			fn, _ := tc["function"].(map[string]any)
			callID := stringFromAny(tc["id"])
			if callID == "" {
				callID = newCallID()
			}
			name := stringFromAny(mapGet(fn, "name"))
			args := stringFromAny(mapGet(fn, "arguments"))
			if args == "" {
				args = "{}"
			}
			outputs = append(outputs, map[string]any{
				"id":        newPrefixedID("fc_"),
				"type":      "function_call",
				"status":    "completed",
				"call_id":   callID,
				"name":      name,
				"arguments": args,
			})
		}
	}

	if text != "" || len(outputs) == 0 {
		content := []any{}
		if text != "" {
			content = []any{
				map[string]any{
					"type":        "output_text",
					"text":        text,
					"annotations": []any{},
				},
			}
		}
		outputs = append(outputs, map[string]any{
			"id":      newPrefixedID("msg_"),
			"type":    "message",
			"status":  "completed",
			"role":    "assistant",
			"content": content,
		})
	}

	status := "completed"
	incompleteReason := ""
	if finish == "length" {
		status = "incomplete"
		incompleteReason = "max_output_tokens"
	}

	usage, _ := chatObj["usage"].(map[string]any)
	respObj := buildResponsesObject(
		newPrefixedID("resp_"),
		time.Now().Unix(),
		status,
		model,
		outputs,
		text,
		usage,
		meta,
		incompleteReason,
	)
	return respObj, res
}
