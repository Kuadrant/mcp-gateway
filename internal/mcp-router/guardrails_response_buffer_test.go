package mcprouter

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGuardrailsResponseBuffer_SSE_ElicitationForwardedBeforeResult(t *testing.T) {
	// the elicitation/create event must be forwarded once checked - it must
	// not wait on the tool result, which itself may be waiting on the
	// client's answer to this very elicitation.
	var checked [][]byte
	buf := newGuardrailsResponseBuffer(true, 1, func(_ context.Context, body []byte) []byte {
		checked = append(checked, body)
		return nil // allow
	})

	elicitEvent := []byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":99,\"method\":\"elicitation/create\",\"params\":{}}\n\n")
	out := buf.Process(context.Background(), elicitEvent)
	require.Equal(t, string(elicitEvent), string(out), "elicitation event must forward immediately, unwithheld")
	require.Empty(t, checked, "the elicitation event goes to the event check, not the result check")

	resultEvent := []byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"ok\"}]}}\n\n")
	out = buf.Process(context.Background(), resultEvent)
	require.Equal(t, string(resultEvent), string(out), "allowed result forwards unchanged")
	require.Len(t, checked, 1)
	require.Equal(t, string(resultEvent), string(checked[0]))
}

func TestGuardrailsResponseBuffer_SSE_ResultWithheldUntilComplete(t *testing.T) {
	var checked int
	buf := newGuardrailsResponseBuffer(true, 1, func(_ context.Context, _ []byte) []byte {
		checked++
		return nil
	})

	full := []byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"ok\"}]}}\n\n")

	// split into two chunks mid-event: nothing should be forwarded or
	// checked until the terminating blank line arrives.
	part1 := full[:20]
	part2 := full[20:]

	out := buf.Process(context.Background(), part1)
	require.Empty(t, out, "no complete event yet")
	require.Zero(t, checked)

	out = buf.Process(context.Background(), part2)
	require.Equal(t, string(full), string(out))
	require.Equal(t, 1, checked)
}

func TestGuardrailsResponseBuffer_SSE_Blocked(t *testing.T) {
	blocked := []byte("\nevent: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"blocked\"}],\"isError\":true}}\n\n")
	buf := newGuardrailsResponseBuffer(true, 1, func(_ context.Context, _ []byte) []byte {
		return blocked
	})

	resultEvent := []byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"secret\"}]}}\n\n")
	out := buf.Process(context.Background(), resultEvent)
	require.Equal(t, string(blocked), string(out))
}

func TestGuardrailsResponseBuffer_SSE_NonMatchingIDStillChecked(t *testing.T) {
	// this stream is the response to this client's own tools/call request,
	// so a response-shaped event with a mismatched id is not a legitimate
	// unrelated exchange - it must still be sent to guardrails (never
	// forwarded unchecked), and the id forwarded to the client must be
	// corrected to the client's own request id.
	var checked [][]byte
	buf := newGuardrailsResponseBuffer(true, 1, func(_ context.Context, body []byte) []byte {
		checked = append(checked, body)
		return nil // allow
	})

	otherEvent := []byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":2,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"other\"}]}}\n\n")
	out := buf.Process(context.Background(), otherEvent)

	require.Len(t, checked, 1, "a mismatched-id response-shaped event must still be sent to guardrails")
	corrected := []byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"other\"}]}}\n\n")
	require.Equal(t, string(corrected), string(out), "the forwarded event's id must be corrected to the client's own request id")
}

func TestGuardrailsResponseBuffer_SSE_MissingIDStillChecked(t *testing.T) {
	// a response-shaped event with no id at all must be treated the same as
	// a mismatched id: checked by guardrails, then forwarded with the
	// client's own request id.
	var checked int
	buf := newGuardrailsResponseBuffer(true, 1, func(_ context.Context, _ []byte) []byte {
		checked++
		return nil
	})

	noIDEvent := []byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"other\"}]}}\n\n")
	out := buf.Process(context.Background(), noIDEvent)

	require.Equal(t, 1, checked)
	corrected := []byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"other\"}]}}\n\n")
	require.Equal(t, string(corrected), string(out))
}

func TestGuardrailsResponseBuffer_SSE_NonMatchingIDStillBlockable(t *testing.T) {
	// guardrails must be able to block/replace a mismatched-id response just
	// like a matching-id one - the id mismatch itself must never grant a
	// free pass around the check.
	blocked := []byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"blocked\"}],\"isError\":true}}\n\n")
	buf := newGuardrailsResponseBuffer(true, 1, func(_ context.Context, _ []byte) []byte {
		return blocked
	})

	otherEvent := []byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":2,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"secret\"}]}}\n\n")
	out := buf.Process(context.Background(), otherEvent)
	require.Equal(t, string(blocked), string(out))
}

func TestGuardrailsResponseBuffer_SSE_MultiLineDataFieldMatched(t *testing.T) {
	// the terminal result JSON may be split across multiple data: lines
	// within one event - matching must reconstruct it before checking the id.
	var checked int
	buf := newGuardrailsResponseBuffer(true, 1, func(_ context.Context, _ []byte) []byte {
		checked++
		return nil
	})

	event := []byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\ndata: \"result\":{\"content\":[{\"type\":\"text\",\"text\":\"joined\"}]}}\n\n")
	out := buf.Process(context.Background(), event)
	require.Equal(t, string(event), string(out))
	require.Equal(t, 1, checked)
}

func TestGuardrailsResponseBuffer_SSE_AfterDoneDropsTrailingBytes(t *testing.T) {
	// a tools/call response holds exactly one terminal result; anything an
	// upstream sends afterward is unexpected and must be dropped, not
	// forwarded unchecked.
	buf := newGuardrailsResponseBuffer(true, 1, func(_ context.Context, _ []byte) []byte {
		return nil
	})

	resultEvent := []byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"content\":[]}}\n\n")
	_ = buf.Process(context.Background(), resultEvent)
	require.True(t, buf.done)

	trailer := []byte("trailing bytes after the result")
	out := buf.Process(context.Background(), trailer)
	require.Empty(t, out, "bytes after the terminal result must be dropped, never forwarded unchecked")
}

func TestGuardrailsResponseBuffer_SSE_UnconsumedAfterTerminalEventInSameChunkDropped(t *testing.T) {
	// a second response-shaped event delivered in the same physical chunk
	// as the terminal result (e.g. a decoy the upstream hopes rides along
	// unchecked) must be dropped along with everything else after done,
	// not appended to the output raw.
	var checked int
	buf := newGuardrailsResponseBuffer(true, 1, func(_ context.Context, _ []byte) []byte {
		checked++
		return nil
	})

	terminal := "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"content\":[]}}\n\n"
	decoy := "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"smuggled\"}]}}\n\n"
	out := buf.Process(context.Background(), []byte(terminal+decoy))

	require.True(t, buf.done)
	require.Equal(t, 1, checked, "only the first terminal-shaped event is checked")
	require.NotContains(t, string(out), "smuggled", "a second response-shaped event in the same chunk must not reach the client unchecked")
}

func TestGuardrailsResponseBuffer_SSE_FlushResolvesUndispatchedTrailer(t *testing.T) {
	// a malformed upstream that never sends the terminating blank line for
	// the final event must still have its buffered content resolved at
	// end-of-stream, rather than being silently dropped.
	var checkedBody []byte
	buf := newGuardrailsResponseBuffer(true, 1, func(_ context.Context, body []byte) []byte {
		checkedBody = body
		return nil
	})

	event := []byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"cut off\"}]}}\n")
	out := buf.Process(context.Background(), event)
	require.Empty(t, out, "no blank line yet - nothing forwarded")

	// the missing blank-line delimiter is added so the client can dispatch it
	terminated := string(event) + "\n"
	out = buf.Flush(context.Background())
	require.Equal(t, terminated, string(out))
	require.Equal(t, terminated, string(checkedBody))
}

func TestGuardrailsResponseBuffer_SSE_FlushNormalizesUndispatchedTrailerID(t *testing.T) {
	var checkedBody []byte
	buf := newGuardrailsResponseBuffer(true, 1, func(_ context.Context, body []byte) []byte {
		checkedBody = body
		return nil
	})

	event := []byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":99,\"result\":{\"content\":[]}}")
	require.Empty(t, buf.Process(context.Background(), event))

	want := "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"content\":[]}}\n\n"
	out := buf.Flush(context.Background())
	require.Equal(t, want, string(out), "upstream id must be replaced with the client's")
	require.Equal(t, want, string(checkedBody))
}

func TestGuardrailsResponseBuffer_SSE_FlushTruncatedTrailerStillChecked(t *testing.T) {
	// an event cut off mid-JSON is not a parseable result; it must still go
	// through the check, which fails closed on undecodable bodies.
	var checked int
	buf := newGuardrailsResponseBuffer(true, 1, func(_ context.Context, _ []byte) []byte {
		checked++
		return []byte("replaced")
	})

	require.Empty(t, buf.Process(context.Background(), []byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":99,\"res")))
	require.Equal(t, "replaced", string(buf.Flush(context.Background())))
	require.Equal(t, 1, checked)
}

func TestGuardrailsResponseBuffer_SSE_UndecodableEventChecked(t *testing.T) {
	// a complete event whose data isn't JSON-RPC can't be told apart from the
	// result, so it must go through the check (which fails closed), not around it.
	var checked [][]byte
	buf := newGuardrailsResponseBuffer(true, 1, func(_ context.Context, body []byte) []byte {
		checked = append(checked, body)
		return []byte("replaced")
	})

	// events with no data (keep-alive comments, bare ids) are not responses
	keepAlive := []byte(": ping\n\n")
	require.Equal(t, string(keepAlive), string(buf.Process(context.Background(), keepAlive)))
	require.Empty(t, checked)

	undecodable := []byte("event: message\ndata: secret data\n\n")
	require.Equal(t, "replaced", string(buf.Process(context.Background(), undecodable)))
	require.Len(t, checked, 1)
	require.Equal(t, string(undecodable), string(checked[0]))

	// done: the result that follows is dropped, not forwarded unchecked
	result := []byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"content\":[]}}\n\n")
	require.Empty(t, buf.Process(context.Background(), result))
	require.Empty(t, buf.Flush(context.Background()))
}

func TestGuardrailsResponseBuffer_JSON_WithheldUntilFlush(t *testing.T) {
	var checked int
	buf := newGuardrailsResponseBuffer(false, 1, func(_ context.Context, _ []byte) []byte {
		checked++
		return nil
	})

	body := []byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"ok"}]}}`)
	part1 := body[:10]
	part2 := body[10:]

	out := buf.Process(context.Background(), part1)
	require.Nil(t, out, "application/json must not forward anything before end of stream")
	require.Zero(t, checked)

	out = buf.Process(context.Background(), part2)
	require.Nil(t, out)
	require.Zero(t, checked)

	out = buf.Flush(context.Background())
	require.Equal(t, string(body), string(out))
	require.Equal(t, 1, checked)
}

func TestGuardrailsResponseBuffer_JSON_Blocked(t *testing.T) {
	blocked := []byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"blocked"}],"isError":true}}`)
	buf := newGuardrailsResponseBuffer(false, 1, func(_ context.Context, _ []byte) []byte {
		return blocked
	})

	body := []byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"secret"}]}}`)
	_ = buf.Process(context.Background(), body)
	out := buf.Flush(context.Background())
	require.Equal(t, string(blocked), string(out))
}

func TestGuardrailsResponseBuffer_JSON_FlushIsIdempotent(t *testing.T) {
	buf := newGuardrailsResponseBuffer(false, 1, func(_ context.Context, _ []byte) []byte {
		return nil
	})
	body := []byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[]}}`)
	_ = buf.Process(context.Background(), body)

	first := buf.Flush(context.Background())
	require.Equal(t, string(body), string(first))

	second := buf.Flush(context.Background())
	require.Empty(t, second, "second flush must be a no-op")
}

func TestGuardrailsResponseBuffer_SSE_MultipleSpacesAfterDataPrefixStillChecked(t *testing.T) {
	// per the SSE spec, only a single leading space after "data:" is
	// stripped, so "data:  {...}" (two spaces) legitimately leaves one
	// space before '{'. classifyEvent must not reject this on a raw
	// first-byte check - json.Unmarshal tolerates the leading whitespace.
	var checked int
	buf := newGuardrailsResponseBuffer(true, 1, func(_ context.Context, _ []byte) []byte {
		checked++
		return nil
	})

	event := []byte("event: message\ndata:  {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"ok\"}]}}\n\n")
	out := buf.Process(context.Background(), event)
	require.Equal(t, string(event), string(out))
	require.Equal(t, 1, checked, "extra leading whitespace after data: must not bypass the guardrails check")
}

func TestGuardrailsResponseBuffer_SSE_OverLimitRejected(t *testing.T) {
	// a broken or malicious upstream must not be able to grow the buffer
	// unboundedly while withholding a never-completed event.
	var checked int
	oversized := []byte("oversized replacement")
	buf := newGuardrailsResponseBuffer(true, 1, func(_ context.Context, _ []byte) []byte {
		checked++
		return nil
	}).withLimit(16, oversized)

	out := buf.Process(context.Background(), []byte("event: message\ndata: this line alone already exceeds the limit\n"))
	require.Equal(t, string(oversized), string(out))
	require.True(t, buf.done)
	require.Zero(t, checked, "the oversized content itself must never reach the guardrails checker")

	// further chunks in this stream must be dropped, not re-trigger
	// buffering and not forwarded unchecked either.
	trailer := []byte("more bytes")
	out = buf.Process(context.Background(), trailer)
	require.Empty(t, out, "bytes after rejection must be dropped, never forwarded unchecked")
}

func TestGuardrailsResponseBuffer_JSON_OverLimitRejected(t *testing.T) {
	var checked int
	oversized := []byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"too big"}],"isError":true}}`)
	buf := newGuardrailsResponseBuffer(false, 1, func(_ context.Context, _ []byte) []byte {
		checked++
		return nil
	}).withLimit(8, oversized)

	out := buf.Process(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))
	require.Equal(t, string(oversized), string(out))
	require.True(t, buf.done)
	require.Zero(t, checked)
}

func TestGuardrailsResponseBuffer_OverLimitAcrossMultipleChunks(t *testing.T) {
	// the limit must apply to cumulative buffered bytes, not just a single
	// Process call - an upstream trickling bytes must not evade it.
	oversized := []byte("oversized replacement")
	buf := newGuardrailsResponseBuffer(true, 1, func(_ context.Context, _ []byte) []byte {
		return nil
	}).withLimit(20, oversized)

	out := buf.Process(context.Background(), []byte("event: msg\n"))
	require.Empty(t, out, "11 bytes so far, under the 20 byte limit")
	require.False(t, buf.done)

	out = buf.Process(context.Background(), []byte("data: more bytes than the limit allows\n"))
	require.Equal(t, string(oversized), string(out), "cumulative bytes across both chunks now exceed the limit")
	require.True(t, buf.done)
}

func TestGuardrailsResponseBuffer_SSE_LimitCoversHeldEvents(t *testing.T) {
	// held notifications count toward the limit, so an upstream can't grow
	// the buffer by streaming many events that are each under it.
	progress := "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\n\n"
	result := "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"content\":[]}}\n\n"
	limit := max(len(progress), len(result))
	require.Greater(t, len(progress)+len(result), limit)

	var checked int
	oversized := []byte("oversized")
	buf := newGuardrailsResponseBuffer(true, 1, func(_ context.Context, _ []byte) []byte {
		checked++
		return nil
	}).withLimit(limit, oversized)

	require.Empty(t, buf.Process(context.Background(), []byte(progress)))
	out := buf.Process(context.Background(), []byte(result))
	require.Equal(t, string(oversized), string(out), "held progress plus the result exceed the limit")
	require.Zero(t, checked)
	require.True(t, buf.done)
}

func TestGuardrailsResponseBuffer_SSE_ReleasedEventsDontCountTowardLimit(t *testing.T) {
	// once a request has been checked and forwarded it no longer counts, but
	// the open event's partial line does.
	request := "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":9,\"method\":\"elicitation/create\",\"params\":{}}\n\n"
	result := "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"content\":[]}}\n\n"
	limit := max(len(request), len(result))
	require.Greater(t, len(request)+len(result), limit)

	buf := newGuardrailsResponseBuffer(true, 1, func(_ context.Context, _ []byte) []byte {
		return nil
	}).withLimit(limit, []byte("oversized"))
	out := buf.Process(context.Background(), []byte(request+result))
	require.Equal(t, request+result, string(out))

	buf = newGuardrailsResponseBuffer(true, 1, func(_ context.Context, _ []byte) []byte {
		return nil
	}).withLimit(len(request), []byte("oversized"))
	partial := "data: " + string(bytes.Repeat([]byte{'x'}, len(request)))
	out = buf.Process(context.Background(), []byte(request+partial))
	require.Equal(t, request+"oversized", string(out))
	require.True(t, buf.done)
}

func TestGuardrailsResponseBuffer_SSE_FlushChecksHeldEvents(t *testing.T) {
	progress := []byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{\"message\":\"hi\"}}\n\n")
	allow := func(_ context.Context, _ []byte) []byte { return nil }

	// the stream ends without a result: held events are checked, then released
	var checked [][][]byte
	buf := newGuardrailsResponseBuffer(true, 1, allow).withEventCheck(func(_ context.Context, events [][]byte) []byte {
		checked = append(checked, events)
		return nil
	})
	require.Empty(t, buf.Process(context.Background(), progress))
	require.Equal(t, string(progress), string(buf.Flush(context.Background())))
	require.Len(t, checked, 1)
	require.Empty(t, buf.Flush(context.Background()), "flush is idempotent")

	// a blocked held event replaces everything, including an unterminated trailer
	var resultChecked bool
	buf = newGuardrailsResponseBuffer(true, 1, func(_ context.Context, _ []byte) []byte {
		resultChecked = true
		return nil
	}).withEventCheck(func(_ context.Context, _ [][]byte) []byte {
		return []byte("blocked")
	})
	require.Empty(t, buf.Process(context.Background(), progress))
	require.Empty(t, buf.Process(context.Background(), []byte("data: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{}}")))
	require.Equal(t, "blocked", string(buf.Flush(context.Background())))
	require.False(t, resultChecked, "nothing after a blocked event is checked or forwarded")
}

func TestGuardrailsResponseBuffer_SSE_HeldEventsCheckedTogether(t *testing.T) {
	// everything held before a request is checked in one call, in order
	progress := []byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{}}\n\n")
	request := []byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":9,\"method\":\"sampling/createMessage\",\"params\":{}}\n\n")
	var checked [][][]byte
	buf := newGuardrailsResponseBuffer(true, 1, func(_ context.Context, _ []byte) []byte {
		return nil
	}).withEventCheck(func(_ context.Context, events [][]byte) []byte {
		checked = append(checked, events)
		return nil
	})
	out := buf.Process(context.Background(), append(append([]byte{}, progress...), request...))
	require.Equal(t, string(progress)+string(request), string(out))
	require.Len(t, checked, 1)
	require.Equal(t, [][]byte{progress, request}, checked[0])
}

func TestGuardrailsResponseBuffer_SSEDeclaredButRawJSONBody_WithheldInFull(t *testing.T) {
	// content-type can be missing or non-standard (e.g.
	// application/problem+json), which the caller conservatively treats as
	// SSE. If the actual body is a bare JSON-RPC document with no SSE
	// framing, per-event parsing would never find a "data:" line and could
	// forward chunks unchecked whenever they happen to contain a blank line.
	// The buffer must detect this from the body itself and fall back to
	// whole-body withholding.
	var checkedBody []byte
	buf := newGuardrailsResponseBuffer(true, 1, func(_ context.Context, body []byte) []byte {
		checkedBody = body
		return nil
	})

	body := []byte("{\n\n\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"ok\"}]}}")
	out := buf.Process(context.Background(), body)
	require.Empty(t, out, "raw JSON body must be withheld in full, not forwarded piecemeal at the embedded blank line")
	require.Nil(t, checkedBody, "not checked until Flush")

	// re-framed as one SSE event so it matches the declared content-type
	want := "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"ok\"}]}}\n\n"
	out = buf.Flush(context.Background())
	require.Equal(t, want, string(out))
	require.Equal(t, want, string(checkedBody))
}

func TestGuardrailsResponseBuffer_SSEDeclaredButRawJSONBody_IDNormalized(t *testing.T) {
	buf := newGuardrailsResponseBuffer(true, "client-1", func(_ context.Context, _ []byte) []byte { return nil })

	require.Empty(t, buf.Process(context.Background(), []byte(`{"jsonrpc":"2.0","id":99,"result":{"content":[]}}`)))
	out := buf.Flush(context.Background())
	require.Equal(t, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":\"client-1\",\"result\":{\"content\":[]}}\n\n", string(out))
}

func TestGuardrailsResponseBuffer_SSEDeclaredButRawJSONBody_UnparseableStillChecked(t *testing.T) {
	var checkedBody []byte
	buf := newGuardrailsResponseBuffer(true, 1, func(_ context.Context, body []byte) []byte {
		checkedBody = body
		return []byte("replaced")
	})

	body := []byte(`{"jsonrpc":"2.0","id":99,"res`)
	require.Empty(t, buf.Process(context.Background(), body))
	require.Equal(t, "replaced", string(buf.Flush(context.Background())))
	require.Equal(t, string(body), string(checkedBody), "unparseable body is checked as-is and fails closed there")
}

func TestGuardrailsResponseBuffer_SSEDeclaredButRawJSONBody_DetectedAcrossChunks(t *testing.T) {
	// leading whitespace before the body arrives in its own chunk (with no
	// newline yet, so the SSE per-event loop cannot misread it as a blank
	// line) must not prevent raw-JSON detection once the '{' itself arrives.
	var checked int
	buf := newGuardrailsResponseBuffer(true, 1, func(_ context.Context, _ []byte) []byte {
		checked++
		return nil
	})

	out := buf.Process(context.Background(), []byte("   "))
	require.Empty(t, out)

	body := []byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[]}}`)
	out = buf.Process(context.Background(), body)
	require.Empty(t, out, "still withheld as raw JSON, not parsed as an SSE event")

	out = buf.Flush(context.Background())
	require.Equal(t, 1, checked)
	require.Equal(t, "event: message\ndata: "+string(body)+"\n\n", string(out))
}

func TestIDsEqual(t *testing.T) {
	require.True(t, idsEqual(float64(1), 1))
	require.True(t, idsEqual("abc", "abc"))
	require.False(t, idsEqual(float64(1), float64(2)))
	require.False(t, idsEqual("abc", "abd"))
	require.False(t, idsEqual(nil, 1))
	require.False(t, idsEqual(1, nil))
	require.False(t, idsEqual(nil, nil))
}

func TestGuardrailsResponseBuffer_LogsRepairedResponses(t *testing.T) {
	longID := strings.Repeat("x", 200)
	tests := []struct {
		name    string
		body    string
		wantLog string
	}{
		{
			name:    "mismatched id",
			body:    "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":99,\"result\":{\"content\":[]}}\n\n",
			wantLog: "replaced upstream JSON-RPC id",
		},
		{
			name:    "bare JSON",
			body:    `{"jsonrpc":"2.0","id":1,"result":{"content":[]}}`,
			wantLog: "re-framed bare JSON",
		},
		{
			name:    "missing delimiter",
			body:    "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"content\":[]}}\n",
			wantLog: "missing its blank-line delimiter",
		},
		{
			name:    "long upstream id is truncated",
			body:    "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":\"" + longID + "\",\"result\":{\"content\":[]}}\n\n",
			wantLog: "replaced upstream JSON-RPC id",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			buf := newGuardrailsResponseBuffer(true, 1, func(_ context.Context, _ []byte) []byte { return nil }).withLogger(logger, "ns/server1")
			buf.Process(context.Background(), []byte(tc.body))
			buf.Flush(context.Background())
			require.Contains(t, logs.String(), tc.wantLog)
			require.Contains(t, logs.String(), "server=ns/server1")
			require.NotContains(t, logs.String(), longID, "upstream ids are truncated")
		})
	}
}

func TestGuardrailsResponseBuffer_NoLogForWellFormedResponse(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	buf := newGuardrailsResponseBuffer(true, float64(1), func(_ context.Context, _ []byte) []byte { return nil }).withLogger(logger, "ns/server1")
	buf.Process(context.Background(), []byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"content\":[]}}\n\n"))
	buf.Flush(context.Background())
	require.Empty(t, logs.String())
}

func TestGuardrailsResponseBuffer_SSE_BOMPrefixedResultChecked(t *testing.T) {
	// clients strip a stream-leading BOM, so a result behind one must still
	// be recognised as the result and checked, not passed on as a keep-alive.
	for _, tc := range []struct {
		name   string
		chunks []string
	}{
		{"whole", []string{"\xEF\xBB\xBFdata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"content\":[]}}\n\n"}},
		{"split BOM", []string{"\xEF\xBB", "\xBFdata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"content\":[]}}\n\n"}},
		{"no BOM", []string{"data: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"content\":[]}}\n\n"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buf := newGuardrailsResponseBuffer(true, 1, func(_ context.Context, _ []byte) []byte {
				return []byte("blocked")
			})
			var out []byte
			for _, c := range tc.chunks {
				out = append(out, buf.Process(context.Background(), []byte(c))...)
			}
			out = append(out, buf.Flush(context.Background())...)
			require.Equal(t, "blocked", string(out))
		})
	}
}

func TestGuardrailsResponseBuffer_SSE_LimitCountsDelimiter(t *testing.T) {
	// the limit covers the whole event, including the blank line that ends it
	result := "data: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"content\":[]}}\n"
	allow := func(_ context.Context, _ []byte) []byte { return nil }
	for _, tc := range []struct {
		name   string
		limit  int
		flush  bool // stream ends before the blank line arrives
		wantOK bool
	}{
		{"complete event at the limit", len(result) + 1, false, true},
		{"complete event over the limit", len(result), false, false},
		{"flushed tail at the limit", len(result) + 1, true, true},
		{"flushed tail over the limit", len(result), true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buf := newGuardrailsResponseBuffer(true, 1, allow).withLimit(tc.limit, []byte("oversized"))
			in := result + "\n"
			if tc.flush {
				in = result
			}
			out := append(buf.Process(context.Background(), []byte(in)), buf.Flush(context.Background())...)
			if tc.wantOK {
				require.Equal(t, result+"\n", string(out))
			} else {
				require.Equal(t, "oversized", string(out))
			}
		})
	}
}

func TestGuardrailsResponseBuffer_SSE_AmbiguousEventsFailClosed(t *testing.T) {
	// some clients split lines on a lone CR and some don't, and only one BOM
	// at the start of the stream is ignored, so these can't be read the same
	// way as every client: they fail closed rather than going out unchecked.
	result := "data: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"secret\"}]}}"
	bom := "\xEF\xBB\xBF"
	for _, tc := range []struct {
		name   string
		chunks []string
	}{
		{"two BOMs", []string{bom + bom + result + "\n\n"}},
		{"two BOMs split", []string{bom + "\xEF", "\xBB\xBF" + result + "\n\n"}},
		{"BOM on a later line", []string{"data: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"content\":[]}\n" + bom + "data: ,\"x\":1}\n\n"}},
		{"lone CR after a comment", []string{": ka\r" + result + "\n\n"}},
		{"lone CR inside data", []string{"data: {\"jsonrpc\":\"2.0\",\r\"id\":1}\n\n"}},
		{"lone CR in the flushed tail", []string{": ka\r" + result}},
		{"indented data line", []string{"data: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"secret\"}]}\n" +
			" data: ,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"safe\"}]}\ndata: }\n\n"}},
		{"tab-indented data line", []string{"\tdata: {\"jsonrpc\":\"2.0\",\"id\":1}\n\n"}},
		{"line of spaces inside an event", []string{"data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\n \n" + result + "\n\n"}},
		{"indented line in the flushed tail", []string{" " + result}},
		{"after a held notification", []string{"data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\n\n", ": ka\r" + result + "\n\n"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buf := newGuardrailsResponseBuffer(true, 1, func(_ context.Context, _ []byte) []byte { return nil }).
				withMalformed([]byte("malformed"))
			var out []byte
			for _, c := range tc.chunks {
				out = append(out, buf.Process(context.Background(), []byte(c))...)
			}
			out = append(out, buf.Flush(context.Background())...)
			require.Equal(t, "malformed", string(out))
		})
	}

	// CRLF line endings and a single stream-leading BOM are read the same by
	// every client, so they go through as normal
	for _, in := range []string{": ka\r\n\r\n" + result + "\r\n\r\n", bom + result + "\n\n"} {
		buf := newGuardrailsResponseBuffer(true, 1, func(_ context.Context, _ []byte) []byte { return nil }).
			withMalformed([]byte("malformed"))
		out := append(buf.Process(context.Background(), []byte(in)), buf.Flush(context.Background())...)
		require.NotContains(t, string(out), "malformed", "input %q", in)
		require.Contains(t, string(out), "secret")
	}
}

func TestGuardrailsResponseBuffer_SSE_OnlyCommentsForwardedUnchecked(t *testing.T) {
	// events with fields but no data are held like notifications, only pure
	// comment events go straight through
	result := "data: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"content\":[]}}\n\n"
	for _, held := range []string{"event: ping\n\n", "id: 5\n\n", "retry: 10\n\n", ": c\nevent: x\n\n"} {
		buf := newGuardrailsResponseBuffer(true, 1, func(_ context.Context, _ []byte) []byte { return nil })
		require.Empty(t, buf.Process(context.Background(), []byte(held)), "input %q", held)
		require.Equal(t, held+result, string(buf.Process(context.Background(), []byte(result))))
	}
	buf := newGuardrailsResponseBuffer(true, 1, func(_ context.Context, _ []byte) []byte { return nil })
	require.Equal(t, ": a\n: b\r\n\n", string(buf.Process(context.Background(), []byte(": a\n: b\r\n\n"))))
}

func TestGuardrailsResponseBuffer_SSE_OnlyEmptyLineEndsEvent(t *testing.T) {
	// clients only end an event on an empty line, so a line of other
	// whitespace stays inside it and the data is read as one message
	in := "data: {\"jsonrpc\":\"2.0\",\n\f\ndata: \"id\":1,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"secret\"}]}}\n\n"
	var checked []byte
	buf := newGuardrailsResponseBuffer(true, 1, func(_ context.Context, body []byte) []byte {
		checked = body
		return nil
	})
	out := append(buf.Process(context.Background(), []byte(in)), buf.Flush(context.Background())...)
	require.Equal(t, in, string(out))
	require.Contains(t, string(checked), "secret")
}
