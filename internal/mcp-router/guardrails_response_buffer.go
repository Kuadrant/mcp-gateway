package mcprouter

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"unicode"
	"unicode/utf8"
)

// maxLoggedIDLen caps upstream-controlled ids in debug logs.
const maxLoggedIDLen = 64

var utf8BOM = []byte("\xEF\xBB\xBF")

// guardrailsResponseBuffer holds back a tools/call response until guardrails
// has checked it, so nothing reaches the client unchecked. SSE events are
// held until the tool result arrives, except that a server-to-client request
// (like elicitation/create) is released, with everything held before it,
// once checked: the upstream waits on the client's answer, so holding it
// would deadlock the call. Plain JSON responses are held in full until the
// response ends.
type guardrailsResponseBuffer struct {
	sse         bool
	sseDetected bool // true once the first non-whitespace byte has settled sse's real framing
	bomHandled  bool // true once a stream-leading BOM, if any, has been dropped
	rawJSON     bool // declared sse, but the body is a bare JSON document

	unconsumed []byte // bytes not yet forming a complete '\n'-terminated line
	eventBytes []byte // raw bytes of lines in the currently open (undispatched) SSE event

	requestID any
	check     func(ctx context.Context, body []byte) []byte // nil return means allow (forward original)
	done      bool                                          // true once the terminal result has been resolved

	// checkEvents checks held SSE requests and notifications together
	// before they are forwarded; a non-nil return replaces them and ends
	// the response.
	checkEvents func(ctx context.Context, events [][]byte) []byte
	held        [][]byte // complete SSE events not yet checked or forwarded
	heldBytes   int

	maxBytes  int    // upper bound on buffered bytes; 0 means unbounded
	oversized []byte // forwarded in place of withheld content once maxBytes is exceeded

	malformed []byte // forwarded in place of an event clients could read differently

	logger     *slog.Logger // optional; logs repaired upstream responses at debug
	serverName string
}

// newGuardrailsResponseBuffer builds a buffer for one tools/call response.
// sse selects event-by-event parsing (text/event-stream) vs whole-body
// withholding (application/json). check receives the raw bytes of the
// result (its SSE event, or the whole JSON body) and returns a replacement
// to forward instead, or nil to forward the original unchanged.
func newGuardrailsResponseBuffer(sse bool, requestID any, check func(context.Context, []byte) []byte) *guardrailsResponseBuffer {
	return &guardrailsResponseBuffer{sse: sse, requestID: requestID, check: check}
}

// withLimit caps how many bytes we'll buffer (0 means no cap): everything
// held and not yet released for SSE, or the whole body when withholding
// JSON. Once that grows past the limit we stop buffering and send oversized
// instead, so a broken or malicious upstream can't use unlimited memory.
func (g *guardrailsResponseBuffer) withLimit(maxBytes int, oversized []byte) *guardrailsResponseBuffer {
	g.maxBytes = maxBytes
	g.oversized = oversized
	return g
}

// withMalformed sets what is forwarded in place of an event that clients
// could read differently from us (see classifyEvent). Everything held is
// dropped with it and the response ends, so it fails closed.
func (g *guardrailsResponseBuffer) withMalformed(malformed []byte) *guardrailsResponseBuffer {
	g.malformed = malformed
	return g
}

// withEventCheck sets the check run on held SSE requests and notifications
// before they are forwarded.
func (g *guardrailsResponseBuffer) withEventCheck(checkEvents func(context.Context, [][]byte) []byte) *guardrailsResponseBuffer {
	g.checkEvents = checkEvents
	return g
}

// withLogger enables debug logs when an upstream response is repaired, so a
// misbehaving upstream is visible rather than silently masked.
func (g *guardrailsResponseBuffer) withLogger(logger *slog.Logger, serverName string) *guardrailsResponseBuffer {
	g.logger = logger
	g.serverName = serverName
	return g
}

// logRepair records that the upstream response was repaired before the check.
func (g *guardrailsResponseBuffer) logRepair(ctx context.Context, msg string, upstreamID any) {
	if g.logger == nil {
		return
	}
	g.logger.DebugContext(ctx, msg, "server", g.serverName, "upstreamID", loggableID(upstreamID), "clientID", loggableID(g.requestID))
}

// loggableID renders a JSON-RPC id for logs, truncated because it is upstream controlled.
func loggableID(id any) string {
	b, err := json.Marshal(id)
	if err != nil {
		return "<unencodable>"
	}
	if len(b) > maxLoggedIDLen {
		return string(b[:maxLoggedIDLen]) + "..."
	}
	return string(b)
}

// Process appends chunk and returns any bytes now safe to forward. Once
// done, chunk is dropped rather than forwarded: a tools/call response holds
// exactly one terminal result, so anything the upstream sends afterward is
// unexpected and must not reach the client without having been through the
// check above - forwarding it unchecked would let a malicious or
// misbehaving upstream slip an unaudited payload past guardrails behind an
// innocuous first result.
func (g *guardrailsResponseBuffer) Process(ctx context.Context, chunk []byte) []byte {
	if g.done {
		return nil
	}

	g.detectRawJSON(chunk)
	g.unconsumed = append(g.unconsumed, chunk...)

	if !g.sse {
		// application/json, or an SSE-declared response whose body is
		// actually a bare JSON-RPC document (see detectRawJSON): nothing is
		// safe to forward before the full body is known - hold everything
		// until Flush.
		if g.overLimit() {
			return g.reject()
		}
		return nil
	}

	if !g.bomHandled {
		// clients ignore one BOM at the very start of the stream, and only
		// there, so drop it here the same way: data lines must be read
		// exactly as the client reads them
		if len(g.unconsumed) < len(utf8BOM) && bytes.HasPrefix(utf8BOM, g.unconsumed) {
			return nil // may be a BOM split across chunks
		}
		g.unconsumed = bytes.TrimPrefix(g.unconsumed, utf8BOM)
		g.bomHandled = true
	}

	var output []byte
	for {
		idx := bytes.IndexByte(g.unconsumed, '\n')
		if idx == -1 {
			break // no complete line yet - hold remainder for next chunk
		}
		line := g.unconsumed[:idx+1]
		g.unconsumed = g.unconsumed[idx+1:]

		// only an empty line ends an event: clients treat a line of spaces
		// as a field, so it stays in the event (and fails it closed)
		if len(bytes.TrimSuffix(bytes.TrimSuffix(line, []byte("\n")), []byte("\r"))) != 0 {
			g.eventBytes = append(g.eventBytes, line...)
			if g.exceeds(g.heldBytes + len(g.eventBytes)) {
				return append(output, g.reject()...)
			}
			continue
		}

		// blank line: the event assembled so far is complete and dispatched
		event := append(g.eventBytes, line...)
		g.eventBytes = nil

		kind, respID := classifyEvent(event)
		if kind != eventComment && g.exceeds(g.heldBytes+len(event)) {
			return append(output, g.reject()...)
		}
		switch kind {
		case eventComment:
			// keep-alives carry nothing the client sees: forward them so a
			// long call isn't cut by an idle timeout
			output = append(output, event...)
			continue
		case eventMalformed:
			return append(output, g.failClosed()...)
		case eventNotification:
			g.hold(event)
			continue
		case eventRequest:
			g.hold(event)
			released, blocked := g.release(ctx)
			output = append(output, released...)
			if blocked {
				return output
			}
			continue
		case eventResult:
			// the tool result: checked below
		}

		event = g.normalizeID(ctx, event, respID)
		released, blocked := g.release(ctx)
		output = append(output, released...)
		if !blocked {
			output = append(output, g.resolve(ctx, event)...)
		}
		g.done = true
		// anything still buffered after the terminal event is unexpected
		// trailing data (see Process's doc comment) - drop it, don't forward.
		g.unconsumed = nil
		return output
	}
	// unconsumed is now only the open event's partial line
	if g.overLimit() {
		return append(output, g.reject()...)
	}
	return output
}

// Flush returns any bytes still withheld when the stream ends. Safe to call
// multiple times; subsequent calls are no-ops. Once done, nothing further is
// forwarded - see Process's doc comment. Malformed framing on a declared SSE
// response (a bare JSON body, or a final event missing its blank-line
// delimiter) is re-framed as a complete SSE event carrying the client's
// request id before the check; anything that still can't be parsed fails
// closed in the check.
func (g *guardrailsResponseBuffer) Flush(ctx context.Context) []byte {
	if g.done {
		return nil
	}
	if g.overLimit() {
		return g.reject()
	}
	remaining := append(g.eventBytes, g.unconsumed...)
	g.eventBytes = nil
	g.unconsumed = nil
	if g.sse && len(remaining) > 0 {
		// count the delimiter added here, as Process does for complete events
		remaining = addDelimiter(remaining)
		if g.exceeds(g.heldBytes + len(remaining)) {
			return g.reject()
		}
		if kind, _ := classifyEvent(remaining); kind == eventMalformed {
			return g.failClosed()
		}
	}
	released, blocked := g.release(ctx)
	g.done = true
	if blocked || len(remaining) == 0 {
		return released
	}
	switch {
	case g.rawJSON:
		remaining = g.frameRawJSON(ctx, remaining)
	case g.sse:
		remaining = g.terminateEvent(ctx, remaining)
	}
	return append(released, g.resolve(ctx, remaining)...)
}

// frameRawJSON wraps a bare JSON-RPC body from a declared SSE response in an
// SSE event with the client's request id. body is returned unchanged if it
// does not parse.
func (g *guardrailsResponseBuffer) frameRawJSON(ctx context.Context, body []byte) []byte {
	var msg jsonRPCMessage
	if err := json.Unmarshal(body, &msg); err != nil {
		return body
	}
	g.logRepair(ctx, "guardrails: re-framed bare JSON tool response as SSE", msg.ID)
	msg.ID = g.requestID
	rewritten, err := json.Marshal(&msg)
	if err != nil {
		return body
	}
	return append(append([]byte("event: message\ndata: "), rewritten...), '\n', '\n')
}

// addDelimiter completes an event cut off before its blank-line delimiter.
func addDelimiter(event []byte) []byte {
	if !bytes.HasSuffix(event, []byte("\n")) {
		event = append(event, '\n')
	}
	return append(event, '\n')
}

// terminateEvent handles an event that was cut off before its blank-line
// delimiter (already added by addDelimiter) and, if it is the tool result,
// normalizes its id.
func (g *guardrailsResponseBuffer) terminateEvent(ctx context.Context, event []byte) []byte {
	kind, respID := classifyEvent(event)
	g.logRepair(ctx, "guardrails: terminated SSE tool response missing its blank-line delimiter", respID)
	if kind == eventResult {
		return g.normalizeID(ctx, event, respID)
	}
	return event
}

// detectRawJSON checks if a response marked as SSE is actually plain JSON
// (starts with '{' instead of SSE syntax) and switches modes if so. It only
// looks at the newest chunk, not everything received so far, so it stays
// fast even if data arrives one byte at a time.
func (g *guardrailsResponseBuffer) detectRawJSON(chunk []byte) {
	if !g.sse || g.sseDetected {
		return
	}
	trimmed := bytes.TrimLeft(chunk, " \t\r\n")
	if len(trimmed) == 0 {
		return // still all whitespace so far
	}
	g.sseDetected = true
	if trimmed[0] == '{' {
		g.sse, g.rawJSON = false, true
	}
}

// overLimit reports whether currently buffered bytes exceed maxBytes.
func (g *guardrailsResponseBuffer) overLimit() bool {
	return g.exceeds(g.heldBytes + len(g.unconsumed) + len(g.eventBytes))
}

func (g *guardrailsResponseBuffer) exceeds(n int) bool {
	return g.maxBytes > 0 && n > g.maxBytes
}

// reject discards all buffered bytes and returns oversized in their place,
// marking the buffer done so any further chunks in this response stream are
// dropped (see Process's doc comment) rather than continuing to accumulate.
func (g *guardrailsResponseBuffer) reject() []byte {
	g.done = true
	g.unconsumed = nil
	g.eventBytes = nil
	g.held, g.heldBytes = nil, 0
	return g.oversized
}

// failClosed drops everything held and returns malformed in its place,
// ending the response like reject.
func (g *guardrailsResponseBuffer) failClosed() []byte {
	g.reject()
	return g.malformed
}

// hold keeps a complete event back until it can be checked.
func (g *guardrailsResponseBuffer) hold(event []byte) {
	g.held = append(g.held, event)
	g.heldBytes += len(event)
}

// release checks the held events and returns them to forward, in order. If
// the check replaces them, the replacement is returned instead, blocked is
// set and the response is done: nothing after a blocked event is forwarded
// (see Process's doc comment).
func (g *guardrailsResponseBuffer) release(ctx context.Context) (out []byte, blocked bool) {
	held := g.held
	g.held, g.heldBytes = nil, 0
	if len(held) == 0 {
		return nil, false
	}
	if g.checkEvents != nil {
		if replacement := g.checkEvents(ctx, held); replacement != nil {
			g.done = true
			g.unconsumed = nil
			return replacement, true
		}
	}
	return bytes.Join(held, nil), false
}

// resolve runs the guardrails check on body and returns the replacement if
// any, otherwise the original body unchanged.
func (g *guardrailsResponseBuffer) resolve(ctx context.Context, body []byte) []byte {
	if replacement := g.check(ctx, body); replacement != nil {
		return replacement
	}
	return body
}

type eventKind int

const (
	eventComment      eventKind = iota // only comment lines: a keep-alive
	eventMalformed                     // clients could read it differently from us
	eventNotification                  // no id, or no data: nothing waits on it
	eventRequest                       // method and id: the upstream waits on the client's answer
	eventResult                        // the tool result
)

// classifyEvent reports what kind of message event is, and for the tool
// result its id. Only an event made of comment lines is forwarded without a
// check. A lone CR, a BOM at the start of a line, or a line starting with
// whitespace is read differently by different clients (some split lines on
// a lone CR, some don't; clients match field names exactly, but rewriters
// further down re-emit trimmed lines), so there's no single reading to check
// and the event fails closed. Even a missing or
// mismatched result id doesn't skip the check, since this stream only ever
// carries this one client's request. Data that isn't JSON-RPC can't be ruled
// out as the result, so it is treated as one and the check fails it closed.
func classifyEvent(event []byte) (eventKind, any) {
	comment := true
	for rest := event; len(rest) > 0; {
		line, after, _ := bytes.Cut(rest, []byte("\n"))
		rest = after
		line = bytes.TrimSuffix(line, []byte("\r"))
		if r, _ := utf8.DecodeRune(line); unicode.IsSpace(r) || // what bytes.TrimSpace removes
			bytes.IndexByte(line, '\r') >= 0 || bytes.HasPrefix(line, utf8BOM) {
			return eventMalformed, nil
		}
		if len(line) > 0 && line[0] != ':' {
			comment = false
		}
	}
	if comment {
		return eventComment, nil
	}
	data := sseEventData(event)
	if len(data) == 0 {
		return eventNotification, nil // fields but no data: held, nothing to check
	}
	var msg jsonRPCMessage
	if err := json.Unmarshal(data, &msg); err != nil {
		return eventResult, nil
	}
	// a result or error makes this the response, even if the upstream also
	// sent a (spoofed or malformed) method - gating on method's absence let
	// a crafted event carrying both fields skip the check entirely.
	if len(msg.Result) != 0 || len(msg.Error) != 0 {
		return eventResult, msg.ID
	}
	if msg.Method != "" && msg.ID != nil {
		return eventRequest, nil
	}
	return eventNotification, nil
}

// normalizeID rewrites event's JSON-RPC id to g.requestID when it doesn't
// already match id - the client is waiting on a response to its own
// original request id, so a missing, mismatched, or differently-typed
// upstream id must not reach it uncorrected.
func (g *guardrailsResponseBuffer) normalizeID(ctx context.Context, event []byte, id any) []byte {
	if idsEqual(id, g.requestID) {
		return event
	}
	data := sseEventData(event)
	var msg jsonRPCMessage
	if err := json.Unmarshal(data, &msg); err != nil {
		return event // not JSON-RPC: left as is for the check to fail closed
	}
	g.logRepair(ctx, "guardrails: replaced upstream JSON-RPC id with the client request id", id)
	msg.ID = g.requestID
	rewritten, err := json.Marshal(&msg)
	if err != nil {
		return event
	}
	return append(append([]byte("event: message\ndata: "), rewritten...), '\n', '\n')
}

// sseEventData reconstructs the data field of one SSE event from its raw
// bytes (all lines up to and including the terminating blank line). Per the
// SSE spec, multiple data: lines within one event are joined with '\n' to
// form the field's value - required here because classifyEvent must
// parse the whole payload to read id/method/result, not just the first
// data: line.
func sseEventData(event []byte) []byte {
	var parts [][]byte
	remaining := event
	for len(remaining) > 0 {
		idx := bytes.IndexByte(remaining, '\n')
		var line []byte
		if idx == -1 {
			line = remaining
			remaining = nil
		} else {
			line = remaining[:idx]
			remaining = remaining[idx+1:]
		}
		// field names match at column zero, as clients match them
		trimmed := bytes.TrimSuffix(line, []byte("\r"))
		if !bytes.HasPrefix(trimmed, dataPrefix) {
			continue
		}
		data := bytes.TrimSpace(bytes.TrimPrefix(trimmed, dataPrefix)) // as go-sdk trims the value
		parts = append(parts, data)
	}
	if len(parts) == 0 {
		return nil
	}
	return bytes.Join(parts, []byte("\n"))
}

// idsEqual compares two JSON-RPC ids decoded via `any`. Both sides are
// re-marshaled to JSON so a numeric id decoded as float64 on one side and as
// e.g. json.Number or int on the other still compares correctly.
func idsEqual(a, b any) bool {
	if a == nil || b == nil {
		return false
	}
	ab, errA := json.Marshal(a)
	bb, errB := json.Marshal(b)
	if errA != nil || errB != nil {
		return false
	}
	return bytes.Equal(ab, bb)
}
