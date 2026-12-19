package mcprouter

import (
	"bytes"
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"github.com/Kuadrant/mcp-gateway/internal/routing"
)

// member names of the structs below, for decodeMembers
var (
	jsonRPCMembers     = [][]byte{[]byte("jsonrpc"), []byte("id"), []byte("method"), []byte("params"), []byte("result"), []byte("error")}
	resultMembers      = [][]byte{[]byte("content"), []byte("isError"), []byte("resultType")}
	contentMembers     = [][]byte{[]byte("type"), []byte("text")}
	progressMembers    = [][]byte{[]byte("message")}
	logMembers         = [][]byte{[]byte("logger"), []byte("data")}
	elicitationMembers = [][]byte{[]byte("message"), []byte("url"), []byte("requestedSchema")}
	samplingMembers    = [][]byte{[]byte("systemPrompt"), []byte("messages")}
)

// decodeMembers unmarshals data into v and rejects it if one of members
// appears more than once under any case variant. encoding/json fills a field
// from every case variant and keeps the last, while TS and Python clients
// only read the exact name, so "params" next to "PARAMS" would have us check
// a different value than the client reads.
func decodeMembers(data []byte, v any, members [][]byte) error {
	if err := json.Unmarshal(data, v); err != nil {
		return err
	}
	return routing.CheckDuplicateMembers(data, members)
}

// extractToolResponseText pulls out and joins all the text from a tool
// call's result, whether it's plain JSON or an SSE stream. isError reports
// whether the upstream marked the result as a failed call, so a redacted
// replacement can keep that outcome. inputRequired reports a 2026-07-28
// input_required result; the caller decides what that means for its
// protocol version. ok is false when
// the body could not be reliably parsed as a JSON-RPC response - callers
// must treat that as "guardrails could not evaluate this", never as
// "nothing to check", since silently forwarding undecodable content would
// let a malformed or adversarial upstream bypass guardrails. When ok is
// true, a nil text means the result was decoded but genuinely carries no
// text content (e.g. image-only), which is safe to pass through unchanged.
func extractToolResponseText(body []byte) (text []byte, isError, inputRequired, ok bool) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		texts, isError, inputRequired, ok := extractTextFromResultJSON(trimmed)
		return joinTexts(texts), isError, inputRequired, ok
	}
	texts, isError, inputRequired, ok := extractSSETexts(body)
	return joinTexts(texts), isError, inputRequired, ok
}

// extractSSETexts splits body into SSE events (separated by blank lines)
// and extracts the text from each one. Events with a data: field spread
// across multiple lines are stitched back together first so they parse.
// CRLF and lone CR line endings are normalized to LF first, per the SSE
// spec. isError is true if any event is an isError result. ok is false if
// any event failed to decode - see extractTextFromResultJSON.
func extractSSETexts(body []byte) (texts []string, isError, inputRequired, ok bool) {
	body = normalizeLineEndings(body)
	ok = true
	var eventBytes []byte
	remaining := body
	for len(remaining) > 0 {
		idx := bytes.IndexByte(remaining, '\n')
		var line []byte
		if idx == -1 {
			line = remaining
			remaining = nil
		} else {
			line = remaining[:idx+1]
			remaining = remaining[idx+1:]
		}
		if len(bytes.TrimSpace(line)) != 0 {
			eventBytes = append(eventBytes, line...)
			continue
		}
		if len(eventBytes) == 0 {
			continue // stray/leading blank line, not a real event boundary
		}
		// blank line: the event assembled so far is complete
		event := append(eventBytes, line...)
		eventBytes = nil
		eventTexts, eventIsError, eventInputRequired, eventOK := extractSSEEventTexts(event)
		texts = append(texts, eventTexts...)
		isError = isError || eventIsError
		inputRequired = inputRequired || eventInputRequired
		ok = ok && eventOK
	}
	// a trailing event with no terminating blank line (e.g. a truncated body)
	if len(eventBytes) > 0 {
		eventTexts, eventIsError, eventInputRequired, eventOK := extractSSEEventTexts(eventBytes)
		texts = append(texts, eventTexts...)
		isError = isError || eventIsError
		inputRequired = inputRequired || eventInputRequired
		ok = ok && eventOK
	}
	return texts, isError, inputRequired, ok
}

// normalizeLineEndings rewrites CRLF and lone CR line endings to LF so the
// '\n'-based splitting above and in sseEventData handles any of the three
// line-ending forms the SSE spec allows.
func normalizeLineEndings(b []byte) []byte {
	b = bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n"))
	return bytes.ReplaceAll(b, []byte("\r"), []byte("\n"))
}

// extractSSEEventTexts decodes one complete SSE event's reassembled data:
// field as a tools/call result JSON document.
func extractSSEEventTexts(event []byte) (texts []string, isError, inputRequired, ok bool) {
	data := sseEventData(event)
	if len(data) == 0 {
		return nil, false, false, false
	}
	return extractTextFromResultJSON(data)
}

func joinTexts(texts []string) []byte {
	if len(texts) == 0 {
		return nil
	}
	return []byte(strings.Join(texts, "\n"))
}

type toolResultContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type toolCallResultPayload struct {
	Content []json.RawMessage `json:"content"`
	IsError bool              `json:"isError"`
	// raw so an odd value from a 2025 upstream can't fail the decode
	ResultType json.RawMessage `json:"resultType"`
}

// isInputRequired decodes the raw value rather than comparing bytes, so an
// escaped form like "\u0069nput_required" still counts. non-strings are false.
func isInputRequired(raw json.RawMessage) bool {
	var rt string
	return len(raw) > 0 && raw[0] == '"' && json.Unmarshal(raw, &rt) == nil && rt == "input_required"
}

// extractTextFromResultJSON extracts text content from a JSON-RPC response's
// result. ok is false when data can't be reliably parsed as a JSON-RPC
// response with a decodable result - callers must fail closed on that, not
// treat it the same as "no text", or a malformed/ambiguous body would bypass
// guardrails unchecked. An error response has no tool result content to
// check either way, so it's ok=true with nil text, same as a result with no
// text items.
func extractTextFromResultJSON(data []byte) (texts []string, isError, inputRequired, ok bool) {
	// reuse jsonRPCMessage from elicitation.go
	var msg jsonRPCMessage
	if err := decodeMembers(data, &msg, jsonRPCMembers); err != nil {
		return nil, false, false, false
	}
	// a response never carries method or params: only result is checked
	// here, so params riding along on one would reach the client unchecked
	if msg.Method != "" || len(msg.Params) != 0 {
		return nil, false, false, false
	}
	if len(msg.Result) == 0 {
		// an error response has no tool result content to check either way;
		// neither result nor error present means this isn't a decodable
		// JSON-RPC response at all.
		return nil, false, false, len(msg.Error) != 0
	}
	var payload toolCallResultPayload
	if err := decodeMembers(msg.Result, &payload, resultMembers); err != nil {
		return nil, false, false, false
	}
	for i := range payload.Content {
		var c toolResultContent
		if err := decodeMembers(payload.Content[i], &c, contentMembers); err != nil {
			return nil, false, false, false
		}
		if c.Type == "text" && c.Text != "" {
			texts = append(texts, c.Text)
		}
	}
	return texts, payload.IsError, isInputRequired(payload.ResultType), true
}

// extractEventsText joins the text a client would see in held SSE requests
// and notifications, so it can be checked before they are forwarded. Events
// without data (comments, keep-alives) carry nothing to check. ok is false
// when an event can't be decoded; callers must fail closed on that.
func extractEventsText(events [][]byte) (text []byte, ok bool) {
	var texts []string
	for i := range events {
		data := sseEventData(events[i])
		if len(data) == 0 {
			continue
		}
		var msg jsonRPCMessage
		if err := decodeMembers(data, &msg, jsonRPCMembers); err != nil {
			return nil, false
		}
		if len(msg.Params) == 0 {
			continue
		}
		if !collectParamsText(msg.Method, msg.Params, &texts) {
			return nil, false
		}
	}
	return joinTexts(texts), true
}

// collectParamsText appends the user-facing text of a request or
// notification's params. Methods we don't recognise have every string
// checked, keys included.
func collectParamsText(method string, raw json.RawMessage, texts *[]string) bool {
	switch method {
	case "notifications/progress":
		var p struct {
			Message string `json:"message"`
		}
		if err := decodeMembers(raw, &p, progressMembers); err != nil {
			return false
		}
		appendNonEmpty(texts, p.Message)
	case "notifications/message":
		var p struct {
			Logger string `json:"logger"`
			Data   any    `json:"data"`
		}
		if err := decodeMembers(raw, &p, logMembers); err != nil {
			return false
		}
		appendNonEmpty(texts, p.Logger)
		collectStrings(p.Data, texts)
	case "elicitation/create":
		var p struct {
			Message         string `json:"message"`
			URL             string `json:"url"`
			RequestedSchema any    `json:"requestedSchema"`
		}
		if err := decodeMembers(raw, &p, elicitationMembers); err != nil {
			return false
		}
		appendNonEmpty(texts, p.Message)
		appendNonEmpty(texts, p.URL)
		// field names, titles and descriptions are shown to the user too
		collectStrings(p.RequestedSchema, texts)
	case "sampling/createMessage":
		var p struct {
			SystemPrompt string `json:"systemPrompt"`
			Messages     any    `json:"messages"`
		}
		if err := decodeMembers(raw, &p, samplingMembers); err != nil {
			return false
		}
		appendNonEmpty(texts, p.SystemPrompt)
		// everything the model reads, including tool_use input and tool
		// results; image and audio content blocks aren't text
		collectSamplingMessages(p.Messages, texts)
	default:
		var params any
		if err := json.Unmarshal(raw, &params); err != nil {
			return false
		}
		collectStrings(params, texts)
	}
	return true
}

func appendNonEmpty(texts *[]string, s string) {
	if s != "" {
		*texts = append(*texts, s)
	}
}

// collectStrings appends the non-empty strings in v, object keys included,
// in key order so the checked text is stable.
func collectStrings(v any, texts *[]string) {
	switch t := v.(type) {
	case string:
		appendNonEmpty(texts, t)
	case []any:
		for i := range t {
			collectStrings(t[i], texts)
		}
	case map[string]any:
		for _, k := range slices.Sorted(maps.Keys(t)) {
			appendNonEmpty(texts, k)
			collectStrings(t[k], texts)
		}
	}
}

// collectSamplingMessages is collectStrings for sampling messages, except
// that image and audio content blocks are skipped. Only objects in a content
// position count as blocks, so tool_use input is always checked in full.
func collectSamplingMessages(v any, texts *[]string) {
	msgs, ok := v.([]any)
	if !ok {
		collectStrings(v, texts)
		return
	}
	for i := range msgs {
		collectWithContent(msgs[i], texts)
	}
}

// collectWithContent collects a message or content block, treating the value
// under its "content" key as content blocks.
func collectWithContent(v any, texts *[]string) {
	m, ok := v.(map[string]any)
	if !ok {
		collectStrings(v, texts)
		return
	}
	for _, k := range slices.Sorted(maps.Keys(m)) {
		appendNonEmpty(texts, k)
		if k == "content" {
			collectContentBlocks(m[k], texts)
			continue
		}
		collectStrings(m[k], texts)
	}
}

// collectContentBlocks collects one content block or a list of them,
// skipping image and audio blocks. Tool results nest their own content.
func collectContentBlocks(v any, texts *[]string) {
	if list, ok := v.([]any); ok {
		for i := range list {
			collectContentBlocks(list[i], texts)
		}
		return
	}
	if m, ok := v.(map[string]any); ok {
		if typ, _ := m["type"].(string); typ == "image" || typ == "audio" {
			return
		}
	}
	collectWithContent(v, texts)
}
