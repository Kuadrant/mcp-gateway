package mcprouter

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestExtractToolResponseText_PlainJSON(t *testing.T) {
	body := []byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"hello world"},{"type":"image","data":"abc"}]}}`)
	got, _, _, ok := extractToolResponseText(body)
	require.True(t, ok)
	require.Equal(t, "hello world", string(got))
}

func TestExtractToolResponseText_PrettyPrintedJSON(t *testing.T) {
	body := []byte(`{
  "jsonrpc": "2.0",
  "id": 1,
  "result": {
    "content": [
      {
        "type": "text",
        "text": "hello world"
      }
    ]
  }
}`)
	got, _, _, ok := extractToolResponseText(body)
	require.True(t, ok)
	require.Equal(t, "hello world", string(got), "pretty-printed JSON must be decoded as one document, not scanned line by line")
}

func TestExtractToolResponseText_UnicodeEscapedTextKey(t *testing.T) {
	// both the "text" type value and the "text" property name are unicode-
	// escaped (\u0074 == 't'), so a raw substring check for `"text"` in the
	// undecoded bytes would miss this content entirely and skip guardrails.
	body := []byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"\u0074ext","\u0074ext":"secret"}]}}`)
	got, _, _, ok := extractToolResponseText(body)
	require.True(t, ok)
	require.Equal(t, "secret", string(got), "unicode-escaped type/text keys must still be decoded and inspected")
}

func TestExtractToolResponseText_MultipleTextItems(t *testing.T) {
	body := []byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"first"},{"type":"text","text":"second"}]}}`)
	got, _, _, ok := extractToolResponseText(body)
	require.True(t, ok)
	require.Equal(t, "first\nsecond", string(got))
}

func TestExtractToolResponseText_SSEWrapped(t *testing.T) {
	body := []byte("\nevent: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"sse text\"}]}}\n\n")
	got, _, _, ok := extractToolResponseText(body)
	require.True(t, ok)
	require.Equal(t, "sse text", string(got))
}

func TestExtractToolResponseText_SSECRLF(t *testing.T) {
	// SSE line endings may be CRLF, not just LF.
	body := []byte("event: message\r\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"sse text\"}]}}\r\n\r\n")
	got, _, _, ok := extractToolResponseText(body)
	require.True(t, ok)
	require.Equal(t, "sse text", string(got), "CRLF line endings must still be recognized as line boundaries")
}

func TestExtractToolResponseText_SSEExtraSpaceAfterColon(t *testing.T) {
	// only one leading space after "data:" is stripped.
	// The second space is part of the field value.
	// Guardrails must still see the text, not silently skip the
	// check because the data field doesn't start with '{' anymore.
	body := []byte("\nevent: message\ndata:  {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"sse text\"}]}}\n\n")
	got, _, _, ok := extractToolResponseText(body)
	require.True(t, ok)
	require.Equal(t, "sse text", string(got), "guardrails must inspect text even with an extra space after the SSE data: colon")
}

func TestExtractToolResponseText_NoTextContent(t *testing.T) {
	body := []byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"image","data":"abc"}]}}`)
	got, _, _, ok := extractToolResponseText(body)
	require.True(t, ok, "a decodable result with no text items is not a failure")
	require.Nil(t, got, "nil when no text items found")
}

func TestExtractToolResponseText_EmptyContent(t *testing.T) {
	body := []byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[]}}`)
	got, _, _, ok := extractToolResponseText(body)
	require.True(t, ok)
	require.Nil(t, got)
}

func TestExtractToolResponseText_EmptyBody(t *testing.T) {
	got, _, _, ok := extractToolResponseText(nil)
	require.True(t, ok)
	require.Nil(t, got)
	got, _, _, ok = extractToolResponseText([]byte{})
	require.True(t, ok)
	require.Nil(t, got)
}

func TestExtractToolResponseText_NotAResult(t *testing.T) {
	// requests and notifications have neither a result nor an error - this
	// isn't a decodable JSON-RPC response at all, so guardrails can't
	// evaluate it and must fail closed rather than silently pass it through.
	body := []byte(`{"jsonrpc":"2.0","method":"tools/call","id":1,"params":{}}`)
	got, _, _, ok := extractToolResponseText(body)
	require.False(t, ok)
	require.Nil(t, got)
}

func TestExtractToolResponseText_ErrorResponse(t *testing.T) {
	body := []byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32600,"message":"bad request"}}`)
	got, _, _, ok := extractToolResponseText(body)
	require.True(t, ok, "an error response has no tool result content to check, which is not a decode failure")
	require.Nil(t, got)
}

func TestExtractToolResponseText_UndecodableBody(t *testing.T) {
	// not valid JSON at all: must fail closed (ok=false), not be treated the
	// same as a legitimately empty/no-text result.
	body := []byte(`not json`)
	got, _, _, ok := extractToolResponseText(body)
	require.False(t, ok)
	require.Nil(t, got)
}

func TestExtractToolResponseText_UndecodableResult(t *testing.T) {
	// "result" present but not a tool-call-shaped payload: must fail closed.
	body := []byte(`{"jsonrpc":"2.0","id":1,"result":"not an object"}`)
	got, _, _, ok := extractToolResponseText(body)
	require.False(t, ok)
	require.Nil(t, got)
}

func TestExtractToolResponseText_MultipleSSEEvents(t *testing.T) {
	// Multiple SSE events are joined with '\n' into a single string for the
	// guardrails check. If the check returns StatusModified, the replacement
	// body is a single SSE event with the merged text — the original multi-event
	// structure is not preserved. In practice tools/call responses are single-event.
	// each event is terminated by its own blank line, per the SSE spec.
	body := []byte(
		"event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"part one\"}]}}\n\n" +
			"event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":2,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"part two\"}]}}\n\n",
	)
	got, _, _, ok := extractToolResponseText(body)
	require.True(t, ok)
	require.Equal(t, "part one\npart two", string(got))
}

func TestExtractToolResponseText_SSEEventWithMultipleDataLines(t *testing.T) {
	// per the SSE spec, multiple data: lines within one event are joined with
	// '\n' before the field is parsed as a single JSON document. Splitting a
	// tool result's JSON body across several data: lines is valid SSE framing
	// and must still be decoded, not skipped.
	body := []byte(
		"event: message\n" +
			"data: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"content\":[{\"type\":\"text\",\n" +
			"data: \"text\":\"reassembled\"}]}}\n" +
			"\n",
	)
	got, _, _, ok := extractToolResponseText(body)
	require.True(t, ok)
	require.Equal(t, "reassembled", string(got), "data: lines split across one event must be reassembled before parsing")
}

func TestExtractToolResponseText_EmptyTextSkipped(t *testing.T) {
	body := []byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":""},{"type":"text","text":"real"}]}}`)
	got, _, _, ok := extractToolResponseText(body)
	require.True(t, ok)
	require.Equal(t, "real", string(got))
}

func TestExtractToolResponseText_IsErrorResult(t *testing.T) {
	// isError:true is an application-level error, not a JSON-RPC error.
	// guardrails must still inspect the text — upstream error details may contain PII.
	body := []byte(`{"jsonrpc":"2.0","id":1,"result":{"isError":true,"content":[{"type":"text","text":"upstream error: connection refused to 192.168.1.1:5432"}]}}`)
	got, isError, _, ok := extractToolResponseText(body)
	require.True(t, ok)
	require.True(t, isError, "the upstream's failed outcome must be reported so a redaction can preserve it")
	require.Equal(t, "upstream error: connection refused to 192.168.1.1:5432", string(got),
		"text in isError results must be extracted for guardrails inspection")
}

func TestExtractToolResponseText_IsErrorSSE(t *testing.T) {
	body := []byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"isError\":true,\"content\":[{\"type\":\"text\",\"text\":\"failed\"}]}}\n\n")
	_, isError, _, ok := extractToolResponseText(body)
	require.True(t, ok)
	require.True(t, isError)
}

func TestExtractToolResponseText_SuccessIsNotError(t *testing.T) {
	body := []byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"ok"}]}}`)
	_, isError, _, ok := extractToolResponseText(body)
	require.True(t, ok)
	require.False(t, isError)
}

func TestExtractToolResponseText_InputRequired(t *testing.T) {
	body := []byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"need more info"}],"inputRequests":{"a":{"method":"elicitation/create"}},"requestState":"s1","resultType":"input_required"}}`)
	got, isError, inputRequired, ok := extractToolResponseText(body)
	require.True(t, ok)
	require.False(t, isError)
	require.True(t, inputRequired)
	require.Equal(t, "need more info", string(got))
}

func TestExtractToolResponseText_NonStringResultType(t *testing.T) {
	// 2025 doesn't define resultType, so a weird value there must not make
	// the body undecodable and fail closed
	body := []byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"ok"}],"resultType":7}}`)
	got, _, inputRequired, ok := extractToolResponseText(body)
	require.True(t, ok)
	require.False(t, inputRequired)
	require.Equal(t, "ok", string(got))
}

func TestExtractToolResponseText_EscapedInputRequired(t *testing.T) {
	body := []byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"x"}],"resultType":"\u0069nput_required"}}`)
	_, _, inputRequired, ok := extractToolResponseText(body)
	require.True(t, ok)
	require.True(t, inputRequired)
}

func TestExtractEventsText(t *testing.T) {
	ev := func(data string) []byte { return []byte("event: message\ndata: " + data + "\n\n") }
	for _, tc := range []struct {
		name   string
		events [][]byte
		want   string
		wantOK bool
	}{
		{
			name:   "progress uses only the message",
			events: [][]byte{ev(`{"jsonrpc":"2.0","method":"notifications/progress","params":{"progressToken":"tok","progress":1,"message":"half"}}`)},
			want:   "half",
			wantOK: true,
		},
		{
			name:   "log uses logger and every string in data",
			events: [][]byte{ev(`{"jsonrpc":"2.0","method":"notifications/message","params":{"level":"info","logger":"db","data":{"b":"two","a":["one"]}}}`)},
			want:   "db\na\none\nb\ntwo",
			wantOK: true,
		},
		{
			name:   "elicitation uses message, url and schema",
			events: [][]byte{ev(`{"jsonrpc":"2.0","id":1,"method":"elicitation/create","params":{"message":"m","url":"https://x","requestedSchema":{"properties":{"f":{"title":"t"}}}}}`)},
			want:   "m\nhttps://x\nproperties\nf\ntitle\nt",
			wantOK: true,
		},
		{
			name:   "sampling uses system prompt and messages, skipping media",
			events: [][]byte{ev(`{"jsonrpc":"2.0","id":1,"method":"sampling/createMessage","params":{"systemPrompt":"sys","messages":[{"content":{"type":"image","data":"QUJD"}},{"content":{"input":{"q":"b"}}}],"maxTokens":5}}`)},
			want:   "sys\ncontent\ncontent\ninput\nq\nb",
			wantOK: true,
		},
		{
			name:   "sampling checks tool_use input even when it looks like media",
			events: [][]byte{ev(`{"jsonrpc":"2.0","id":1,"method":"sampling/createMessage","params":{"messages":[{"content":{"input":{"type":"image","text":"secret"}}},{"content":[{"type":"tool_result","content":[{"type":"audio","data":"QUJD"},{"type":"text","text":"t"}]}]}],"maxTokens":5}}`)},
			want:   "content\ninput\ntext\nsecret\ntype\nimage\ncontent\ncontent\ntext\nt\ntype\ntext\ntype\ntool_result",
			wantOK: true,
		},
		{
			name:   "unknown method checks keys and values",
			events: [][]byte{ev(`{"jsonrpc":"2.0","method":"x/y","params":{"k":["v",1]}}`)},
			want:   "k\nv",
			wantOK: true,
		},
		{
			name:   "events are joined in order, data-less and param-less skipped",
			events: [][]byte{[]byte(": ping\n\n"), ev(`{"jsonrpc":"2.0","method":"x/y"}`), ev(`{"jsonrpc":"2.0","method":"x/y","params":{"a":"1"}}`), ev(`{"jsonrpc":"2.0","method":"notifications/progress","params":{"message":"2"}}`)},
			want:   "a\n1\n2",
			wantOK: true,
		},
		{
			name:   "undecodable data fails",
			events: [][]byte{ev(`not json`)},
		},
		{
			name:   "params of the wrong shape fail",
			events: [][]byte{ev(`{"jsonrpc":"2.0","method":"notifications/progress","params":{"message":5}}`)},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := extractEventsText(tc.events)
			require.Equal(t, tc.wantOK, ok)
			require.Equal(t, tc.want, string(got))
		})
	}
}

func TestExtractEventsText_CaseVariantMembersFailClosed(t *testing.T) {
	// encoding/json reads every case variant into the same field and keeps
	// the last, clients read only the exact name: these can't be checked as
	// the client sees them
	ev := func(data string) []byte { return []byte("event: message\ndata: " + data + "\n\n") }
	for name, data := range map[string]string{
		"params":             `{"jsonrpc":"2.0","method":"notifications/message","params":{"data":"BAD"},"PARAMS":{}}`,
		"method":             `{"jsonrpc":"2.0","method":"notifications/progress","params":{"message":"BAD"},"METHOD":"sampling/createMessage"}`,
		"progress message":   `{"jsonrpc":"2.0","method":"notifications/progress","params":{"message":"BAD","MESSAGE":""}}`,
		"log data":           `{"jsonrpc":"2.0","method":"notifications/message","params":{"data":"BAD","Data":null}}`,
		"log logger":         `{"jsonrpc":"2.0","method":"notifications/message","params":{"logger":"BAD","LOGGER":""}}`,
		"elicitation":        `{"jsonrpc":"2.0","id":1,"method":"elicitation/create","params":{"message":"BAD","Message":""}}`,
		"elicitation url":    `{"jsonrpc":"2.0","id":1,"method":"elicitation/create","params":{"url":"BAD","URL":""}}`,
		"elicitation schema": `{"jsonrpc":"2.0","id":1,"method":"elicitation/create","params":{"requestedSchema":{"title":"BAD"},"requestedschema":{}}}`,
		"sampling prompt":    `{"jsonrpc":"2.0","id":1,"method":"sampling/createMessage","params":{"systemPrompt":"BAD","SYSTEMPROMPT":""}}`,
		"sampling messages":  `{"jsonrpc":"2.0","id":1,"method":"sampling/createMessage","params":{"messages":["BAD"],"Messages":[]}}`,
		"unicode fold":       `{"jsonrpc":"2.0","method":"notifications/message","params":{"data":"BAD"},"paramſ":{}}`,
		"escaped key":        `{"jsonrpc":"2.0","method":"notifications/message","params":{"data":"BAD"},"PARAMS":{}}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, ok := extractEventsText([][]byte{ev(data)})
			require.False(t, ok)
		})
	}

	// params of an unknown method decode into a map, which keeps both
	// spellings, so every string is still checked
	text, ok := extractEventsText([][]byte{ev(`{"jsonrpc":"2.0","method":"x/y","params":{"a":"one","A":"two"}}`)})
	require.True(t, ok)
	require.Equal(t, "A\ntwo\na\none", string(text))
}

func TestExtractToolResponseText_CaseVariantMembersFailClosed(t *testing.T) {
	for name, body := range map[string]string{
		"result":      `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"BAD"}]},"RESULT":{}}`,
		"content":     `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"BAD"}],"Content":[]}}`,
		"text":        `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"BAD","TEXT":""}]}}`,
		"type":        `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"BAD","Type":"image"}]}}`,
		"isError":     `{"jsonrpc":"2.0","id":1,"result":{"content":[],"isError":true,"ISERROR":false}}`,
		"resultType":  `{"jsonrpc":"2.0","id":1,"result":{"content":[],"resultType":"input_required","RESULTTYPE":"complete"}}`,
		"sse wrapped": "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"BAD\"}]},\"RESULT\":{}}\n\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, _, _, ok := extractToolResponseText([]byte(body))
			require.False(t, ok)
		})
	}
}

func TestExtractToolResponseText_ResponseWithRequestMembersFailsClosed(t *testing.T) {
	// only result is checked, so params next to a result or error would reach
	// the client unchecked
	for name, body := range map[string]string{
		"params with result": `{"jsonrpc":"2.0","id":1,"params":{"data":"BAD"},"result":{"content":[]}}`,
		"method with result": `{"jsonrpc":"2.0","id":1,"method":"notifications/message","result":{"content":[]}}`,
		"params with error":  `{"jsonrpc":"2.0","id":1,"method":"notifications/message","params":{"data":"BAD"},"error":{"code":1,"message":"x"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, _, _, ok := extractToolResponseText([]byte(body))
			require.False(t, ok)
		})
	}
}
