// Package mcp implements a hardened, strictly read-only MCP server over stdio.
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/AbrahamCete/prtr-cli/internal/prtr"
)

const (
	defaultProtocolVersion      = "2025-06-18"
	maxFrameBytes               = 2 << 20 // 2 MiB symmetric inbound/outbound frame cap
	maxResponseFrameBytes       = 2 << 20 // 2 MiB per serialized JSON-RPC output payload (excluding trailing '\n')
	maxWriterQueueBytes         = 8 << 20 // 8 MiB cumulative queued outbound byte cap (no empty-queue bypass)
	maxIngressQueueBytes        = 1 << 20 // 1 MiB byte-accounted stdin read-ahead queue (no empty-queue bypass)
	maxIngressEvents            = 256
	ingressEventOverhead        = 64
	maxEncodedRequestIDBytes    = 1024 // Maximum wire-escaped JSON-RPC request id bytes
	reservedErrorEnvelopeBytes  = 256
	maxConcurrentToolCalls      = 4
	maxInflightToolCalls        = 16
	defaultToolTimeout          = 45 * time.Second
	eofDrainTimeout             = 5 * time.Second
	defaultWriteStallTimeout    = 5 * time.Second
	defaultWriteShutdownTimeout = 150 * time.Millisecond
	writerQueueCapacity         = maxInflightToolCalls + 16
	maxJSONValidationDepth      = 64 // Root-inclusive container depth limit
	maxJSONObjectKeys           = 256
	maxJSONTotalMembers         = 4096
	maxJSONTotalTokens          = 16384
	maxJSONKeyBytes             = 1024
	maxJSONAggregateKeyBytes    = 64 << 10
	maxJSONNumberBytes          = 128
	maxErrorMessageRunes        = 512
)

const (
	handshakeUninitialized = iota
	handshakeInitializing
	handshakeReady
)

var (
	supportedProtocolVersions = map[string]bool{
		"2024-11-05": true,
		"2025-03-26": true,
		"2025-06-18": true,
	}
	errFrameTooLarge = errors.New("encoded frame exceeds maxResponseFrame limit")
	errWriteStalled  = errors.New("stdout writer stalled: backpressure timeout")
)

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type toolAnnotations struct {
	ReadOnlyHint    bool `json:"readOnlyHint"`
	DestructiveHint bool `json:"destructiveHint"`
	IdempotentHint  bool `json:"idempotentHint"`
	OpenWorldHint   bool `json:"openWorldHint"`
}

type toolDefinition struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema map[string]any  `json:"inputSchema"`
	Annotations toolAnnotations `json:"annotations"`
}

type toolContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type toolCallResult struct {
	Content []toolContent `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}

type readEvent struct {
	line     []byte
	tooLarge bool
	err      error
}

type activeIDEntry struct {
	token          uint64
	cancel         context.CancelFunc
	clientCanceled *atomic.Bool
}

type queuedFrame struct {
	payload  []byte
	idKey    string
	token    uint64
	canceled *atomic.Bool
}

type serveOptions struct {
	toolTimeout          time.Duration
	eofDrainTimeout      time.Duration
	writeStallTimeout    time.Duration
	writeShutdownTimeout time.Duration
	maxResponseFrame     int
	maxQueuedBytes       int
	maxIngressBytes      int
}

func defaultServeOptions() serveOptions {
	return serveOptions{
		toolTimeout:          defaultToolTimeout,
		eofDrainTimeout:      eofDrainTimeout,
		writeStallTimeout:    defaultWriteStallTimeout,
		writeShutdownTimeout: defaultWriteShutdownTimeout,
		maxResponseFrame:     maxResponseFrameBytes,
		maxQueuedBytes:       maxWriterQueueBytes,
		maxIngressBytes:      maxIngressQueueBytes,
	}
}

// ServeStdio runs a strictly read-only MCP JSON-RPC 2.0 server over stdin/stdout.
func ServeStdio(ctx context.Context, client *prtr.Client, version string, stdin io.Reader, stdout io.Writer) error {
	return serveStdio(ctx, client, version, stdin, stdout, defaultServeOptions())
}

// boundedEscapeBuffer writes UTF-8 JSON bytes while escaping DEL, C1 controls, BiDi
// formatting runes, and U+2028/U+2029, aborting immediately if output exceeds limit.
type boundedEscapeBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *boundedEscapeBuffer) Write(p []byte) (int, error) {
	origLen := len(p)
	for len(p) > 0 {
		r, size := utf8.DecodeRune(p)
		if shouldEscapeDisplayRune(r) {
			if b.buf.Len()+6 > b.limit {
				return 0, errFrameTooLarge
			}
			fmt.Fprintf(&b.buf, "\\u%04x", r)
		} else {
			if b.buf.Len()+size > b.limit {
				return 0, errFrameTooLarge
			}
			b.buf.Write(p[:size])
		}
		p = p[size:]
	}
	return origLen, nil
}

// byteQueueBudget strictly enforces an aggregate queued outbound byte cap with NO empty-queue bypass.
type byteQueueBudget struct {
	mu      sync.Mutex
	max     int
	used    int
	changed chan struct{}
}

func newByteQueueBudget(max int) *byteQueueBudget {
	return &byteQueueBudget{
		max:     max,
		changed: make(chan struct{}),
	}
}

func (b *byteQueueBudget) acquire(ctx context.Context, writerDone <-chan struct{}, stallC <-chan time.Time, n int) error {
	if n <= 0 {
		return nil
	}
	if b.max <= 0 || n > b.max {
		return errors.New("serialized frame exceeds outbound queue byte budget")
	}
	for {
		b.mu.Lock()
		if b.used+n <= b.max {
			b.used += n
			b.mu.Unlock()
			return nil
		}
		ch := b.changed
		b.mu.Unlock()

		select {
		case <-ch:
		case <-writerDone:
			return io.ErrClosedPipe
		case <-ctx.Done():
			return ctx.Err()
		case <-stallC:
			return errWriteStalled
		}
	}
}

func (b *byteQueueBudget) release(n int) {
	if n <= 0 || b.max <= 0 {
		return
	}
	b.mu.Lock()
	b.used -= n
	if b.used < 0 {
		b.used = 0
	}
	close(b.changed)
	b.changed = make(chan struct{})
	b.mu.Unlock()
}

// ingressQueue implements a strict byte-accounted stdin read-ahead queue (1 MiB default,
// NO empty-queue bypass). Valid frames larger than the read-ahead budget (up to 2 MiB)
// wait for the queue to drain and transfer over a synchronous unbuffered handoff channel
// so read-ahead bytes never exceed maxBytes while valid frames <= 2 MiB never deadlock.
type ingressQueue struct {
	mu          sync.Mutex
	maxBytes    int
	queue       []readEvent
	queuedBytes int
	readerDone  bool
	ready       chan struct{}
	spaceAvail  chan struct{}
	emptySig    chan struct{}
	directCh    chan readEvent
}

func newIngressQueue(maxBytes int) *ingressQueue {
	if maxBytes <= 0 {
		maxBytes = maxIngressQueueBytes
	}
	return &ingressQueue{
		maxBytes:   maxBytes,
		ready:      make(chan struct{}, 1),
		spaceAvail: make(chan struct{}, 1),
		emptySig:   make(chan struct{}, 1),
		directCh:   make(chan readEvent),
	}
}

func signalNonBlocking(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (q *ingressQueue) push(ctx context.Context, ev readEvent) bool {
	evBytes := len(ev.line) + ingressEventOverhead
	if evBytes > q.maxBytes {
		// Never bypass the 1 MiB read-ahead buffer: wait until queue is empty, then
		// perform a zero-buffer synchronous handoff directly to the dispatcher.
		for {
			q.mu.Lock()
			empty := len(q.queue) == 0
			q.mu.Unlock()
			if empty {
				break
			}
			select {
			case <-q.emptySig:
			case <-ctx.Done():
				return false
			}
		}
		select {
		case q.directCh <- ev:
			return true
		case <-ctx.Done():
			return false
		}
	}

	for {
		q.mu.Lock()
		if len(q.queue) < maxIngressEvents && q.queuedBytes+evBytes <= q.maxBytes {
			q.queue = append(q.queue, ev)
			q.queuedBytes += evBytes
			q.mu.Unlock()
			signalNonBlocking(q.ready)
			return true
		}
		q.mu.Unlock()

		select {
		case <-q.spaceAvail:
		case <-ctx.Done():
			return false
		}
	}
}

func (q *ingressQueue) closeWriter() {
	q.mu.Lock()
	q.readerDone = true
	q.mu.Unlock()
	signalNonBlocking(q.ready)
}

// pop returns (event, hasEvent, canceled).
func (q *ingressQueue) pop(ctx context.Context) (readEvent, bool, bool) {
	for {
		q.mu.Lock()
		if len(q.queue) > 0 {
			ev := q.queue[0]
			q.queue[0] = readEvent{}
			q.queue = q.queue[1:]
			evBytes := len(ev.line) + ingressEventOverhead
			q.queuedBytes -= evBytes
			if q.queuedBytes < 0 {
				q.queuedBytes = 0
			}
			nowEmpty := len(q.queue) == 0
			q.mu.Unlock()
			signalNonBlocking(q.spaceAvail)
			if nowEmpty {
				signalNonBlocking(q.emptySig)
			}
			return ev, true, false
		}
		done := q.readerDone
		q.mu.Unlock()
		if done {
			return readEvent{}, false, false
		}

		select {
		case ev := <-q.directCh:
			return ev, true, false
		case <-q.ready:
		case <-ctx.Done():
			return readEvent{}, false, true
		}
	}
}

func serveStdio(ctx context.Context, client *prtr.Client, version string, stdin io.Reader, stdout io.Writer, opts serveOptions) error {
	if client == nil {
		client = prtr.NewClient()
	}
	if version == "" {
		version = "dev"
	}
	if opts.toolTimeout <= 0 {
		opts.toolTimeout = defaultToolTimeout
	}
	if opts.eofDrainTimeout <= 0 {
		opts.eofDrainTimeout = eofDrainTimeout
	}
	if opts.writeStallTimeout <= 0 {
		opts.writeStallTimeout = opts.eofDrainTimeout
	}
	if opts.writeShutdownTimeout <= 0 {
		opts.writeShutdownTimeout = defaultWriteShutdownTimeout
	}
	if opts.maxResponseFrame <= 0 {
		opts.maxResponseFrame = maxResponseFrameBytes
	}
	if opts.maxQueuedBytes <= 0 {
		opts.maxQueuedBytes = maxWriterQueueBytes
	}
	if opts.maxIngressBytes <= 0 {
		opts.maxIngressBytes = maxIngressQueueBytes
	}

	sessionCtx, sessionCancel := context.WithCancel(ctx)
	defer sessionCancel()

	var writeErrMu sync.Mutex
	var fatalWriteErr error
	setWriteErr := func(err error) {
		writeErrMu.Lock()
		if fatalWriteErr == nil {
			fatalWriteErr = err
		}
		writeErrMu.Unlock()
	}
	getWriteErr := func() error {
		writeErrMu.Lock()
		defer writeErrMu.Unlock()
		return fatalWriteErr
	}

	var activeMu sync.Mutex
	activeIDs := map[string]activeIDEntry{}
	activeToolCalls := 0
	var tokenSeq atomic.Uint64

	releaseID := func(idKey string, tok uint64) {
		if idKey == "" {
			return
		}
		activeMu.Lock()
		if cur, exists := activeIDs[idKey]; exists && cur.token == tok {
			delete(activeIDs, idKey)
		}
		activeMu.Unlock()
	}

	budget := newByteQueueBudget(opts.maxQueuedBytes)
	outCh := make(chan queuedFrame, writerQueueCapacity)
	writerStop := make(chan struct{})
	writerStopped := make(chan struct{})

	// Single bounded stdout writer goroutine: releases active ID reservation only
	// after stdout.Write completes (or cancellation skip completes).
	go func() {
		defer close(writerStopped)
		for {
			select {
			case frame, ok := <-outCh:
				if !ok {
					return
				}
				if frame.canceled != nil && frame.canceled.Load() {
					budget.release(len(frame.payload))
					releaseID(frame.idKey, frame.token)
					continue
				}
				_, err := stdout.Write(frame.payload)
				budget.release(len(frame.payload))
				releaseID(frame.idKey, frame.token)
				if err != nil {
					setWriteErr(err)
					sessionCancel()
					return
				}
			case <-writerStop:
				return
			}
		}
	}()

	ingress := newIngressQueue(opts.maxIngressBytes)
	go readFrames(sessionCtx, stdin, ingress)

	// marshalBounded encodes resp to a single-line JSON payload, excluding the trailing
	// '\n' from the frame cap check (symmetric 2 MiB payload cap, newline added on write).
	marshalBounded := func(resp rpcResponse) ([]byte, error) {
		if resp.Error != nil {
			resp.Error.Message = capErrorMessage(resp.Error.Message)
		}
		eb := &boundedEscapeBuffer{limit: opts.maxResponseFrame + 1}
		enc := json.NewEncoder(eb)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(resp); err != nil {
			return nil, err
		}
		payload := bytes.TrimSuffix(eb.buf.Bytes(), []byte("\n"))
		if len(payload) > opts.maxResponseFrame {
			return nil, errFrameTooLarge
		}
		return payload, nil
	}

	encodeFrame := func(resp rpcResponse, isToolCall bool) ([]byte, error) {
		payload, err := marshalBounded(resp)
		if err == nil {
			return payload, nil
		}
		if !errors.Is(err, errFrameTooLarge) {
			return nil, err
		}
		if isToolCall {
			fallback := toolJSONResponse(resp.ID, map[string]any{
				"error": map[string]any{
					"code":    "response_too_large",
					"message": fmt.Sprintf("tool response exceeded %d-byte frame limit", opts.maxResponseFrame),
				},
			}, true)
			if p2, err2 := marshalBounded(fallback); err2 == nil {
				return p2, nil
			}
		}
		errWithID := rpcResponse{
			JSONRPC: "2.0",
			ID:      resp.ID,
			Error:   &rpcError{Code: -32603, Message: fmt.Sprintf("response exceeded %d-byte frame limit", opts.maxResponseFrame)},
		}
		if p3, err3 := marshalBounded(errWithID); err3 == nil {
			return p3, nil
		}
		errNullID := rpcResponse{
			JSONRPC: "2.0",
			ID:      json.RawMessage("null"),
			Error:   &rpcError{Code: -32603, Message: fmt.Sprintf("response exceeded %d-byte frame limit", opts.maxResponseFrame)},
		}
		return marshalBounded(errNullID)
	}

	sendTracked := func(resp rpcResponse, isToolCall bool, idKey string, tok uint64, canceled *atomic.Bool) error {
		if canceled != nil && canceled.Load() {
			releaseID(idKey, tok)
			return nil
		}
		if err := getWriteErr(); err != nil {
			releaseID(idKey, tok)
			return err
		}
		payload, err := encodeFrame(resp, isToolCall)
		if err != nil {
			releaseID(idKey, tok)
			return err
		}
		wire := make([]byte, 0, len(payload)+1)
		wire = append(wire, payload...)
		wire = append(wire, '\n')

		stallTimer := time.NewTimer(opts.writeStallTimeout)
		defer stallTimer.Stop()

		if err := budget.acquire(sessionCtx, writerStopped, stallTimer.C, len(wire)); err != nil {
			releaseID(idKey, tok)
			if errors.Is(err, errWriteStalled) {
				setWriteErr(err)
				sessionCancel()
				return err
			}
			if werr := getWriteErr(); werr != nil {
				return werr
			}
			return err
		}

		frame := queuedFrame{payload: wire, idKey: idKey, token: tok, canceled: canceled}
		select {
		case outCh <- frame:
			return nil
		case <-writerStopped:
			budget.release(len(wire))
			releaseID(idKey, tok)
			if err := getWriteErr(); err != nil {
				return err
			}
			return io.ErrClosedPipe
		case <-sessionCtx.Done():
			budget.release(len(wire))
			releaseID(idKey, tok)
			if err := getWriteErr(); err != nil {
				return err
			}
			return sessionCtx.Err()
		case <-stallTimer.C:
			budget.release(len(wire))
			releaseID(idKey, tok)
			setWriteErr(errWriteStalled)
			sessionCancel()
			return errWriteStalled
		}
	}

	sendSync := func(resp rpcResponse, idKey string) error {
		if idKey == "" {
			return sendTracked(resp, false, "", 0, nil)
		}
		tok := tokenSeq.Add(1)
		activeMu.Lock()
		if _, dup := activeIDs[idKey]; dup {
			activeMu.Unlock()
			return sendTracked(rpcResponse{
				JSONRPC: "2.0",
				ID:      json.RawMessage("null"),
				Error:   &rpcError{Code: -32600, Message: "invalid request: duplicate in-flight request id"},
			}, false, "", 0, nil)
		}
		activeIDs[idKey] = activeIDEntry{token: tok}
		activeMu.Unlock()
		return sendTracked(resp, false, idKey, tok, nil)
	}

	sem := make(chan struct{}, maxConcurrentToolCalls)
	var wg sync.WaitGroup
	handshakeState := handshakeUninitialized

	waitWorkers := func(deadline time.Time, immediateCancel bool) (allExited bool, drainTimedOut bool) {
		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()
		waitGrace := func() bool {
			grace := time.NewTimer(opts.writeShutdownTimeout)
			defer grace.Stop()
			select {
			case <-done:
				return true
			case <-grace.C:
				return false
			}
		}
		if immediateCancel {
			sessionCancel()
			return waitGrace(), false
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			sessionCancel()
			return waitGrace(), true
		}
		timer := time.NewTimer(rem)
		defer timer.Stop()
		select {
		case <-done:
			return true, false
		case <-ctx.Done():
			sessionCancel()
			return waitGrace(), false
		case <-timer.C:
			sessionCancel()
			return waitGrace(), true
		}
	}

	shutdown := func(drain time.Duration) error {
		if getWriteErr() != nil {
			drain = 0
		}
		var (
			deadline      time.Time
			allExited     bool
			drainTimedOut bool
		)
		if drain > 0 {
			deadline = time.Now().Add(drain)
			allExited, drainTimedOut = waitWorkers(deadline, false)
		} else {
			deadline = time.Now().Add(opts.writeShutdownTimeout)
			allExited, drainTimedOut = waitWorkers(deadline, true)
		}

		var eofAbandonErr error
		if drain > 0 && drainTimedOut && ctx.Err() == nil && getWriteErr() == nil {
			eofAbandonErr = errors.New("EOF drain timed out: accepted tool call(s) were not delivered")
		}

		if allExited {
			close(outCh)
		}

		waitBudget := opts.writeShutdownTimeout
		if drain > 0 && sessionCtx.Err() == nil && getWriteErr() == nil {
			rem := time.Until(deadline)
			if rem < 0 {
				rem = 0
			}
			waitBudget = rem
		}

		finishWriter := func() error {
			if err := getWriteErr(); err != nil {
				return err
			}
			if eofAbandonErr != nil {
				return eofAbandonErr
			}
			return nil
		}

		if !allExited {
			close(writerStop)
			select {
			case <-writerStopped:
			case <-time.After(opts.writeShutdownTimeout):
			}
			return finishWriter()
		}

		if waitBudget == 0 {
			select {
			case <-writerStopped:
				return finishWriter()
			default:
				if err := finishWriter(); err != nil {
					return err
				}
				if drain > 0 {
					return errors.New("stdout writer timed out during EOF drain: undelivered output")
				}
				return nil
			}
		}

		timer := time.NewTimer(waitBudget)
		defer timer.Stop()
		select {
		case <-writerStopped:
			return finishWriter()
		case <-ctx.Done():
			if drain > 0 {
				grace := time.NewTimer(opts.writeShutdownTimeout)
				defer grace.Stop()
				select {
				case <-writerStopped:
				case <-grace.C:
				}
			}
			return finishWriter()
		case <-timer.C:
			if err := finishWriter(); err != nil {
				return err
			}
			if drain > 0 {
				return errors.New("stdout writer timed out during EOF drain: undelivered output")
			}
			return nil
		}
	}

	maxIDWire := maxEncodedRequestIDBytes
	if opts.maxResponseFrame > reservedErrorEnvelopeBytes {
		if avail := opts.maxResponseFrame - reservedErrorEnvelopeBytes; avail < maxIDWire {
			maxIDWire = avail
		}
	} else if half := opts.maxResponseFrame / 2; half < maxIDWire {
		maxIDWire = half
	}

	sendSimple := func(resp rpcResponse) error {
		if err := sendTracked(resp, false, "", 0, nil); err != nil {
			if werr := shutdown(0); werr != nil {
				return werr
			}
			return err
		}
		return nil
	}

	for {
		ev, ok, canceled := ingress.pop(sessionCtx)
		if canceled {
			return shutdown(0)
		}
		if !ok {
			return shutdown(opts.eofDrainTimeout)
		}

		if ev.err != nil {
			if werr := shutdown(0); werr != nil {
				return werr
			}
			return ev.err
		}
		if ev.tooLarge {
			if err := sendSimple(rpcResponse{
				JSONRPC: "2.0",
				ID:      json.RawMessage("null"),
				Error:   &rpcError{Code: -32600, Message: fmt.Sprintf("invalid request: frame exceeds %d-byte limit", maxFrameBytes)},
			}); err != nil {
				return err
			}
			continue
		}

		trimmed := trimJSONWhitespace(ev.line)
		if len(trimmed) == 0 {
			continue
		}
		if !utf8.Valid(trimmed) {
			if err := sendSimple(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32700, Message: "parse error: invalid UTF-8"}}); err != nil {
				return err
			}
			continue
		}
		if !json.Valid(trimmed) {
			if err := sendSimple(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32700, Message: "parse error: malformed JSON"}}); err != nil {
				return err
			}
			continue
		}
		if hasUnpairedSurrogateInJSON(trimmed) {
			if err := sendSimple(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32700, Message: "parse error: unpaired UTF-16 surrogate escape"}}); err != nil {
				return err
			}
			continue
		}
		if trimmed[0] != '{' {
			if err := sendSimple(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: expected JSON object"}}); err != nil {
				return err
			}
			continue
		}

		if err := validateJSONFrame(trimmed); err != nil {
			if serr := sendSimple(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: " + err.Error()}}); serr != nil {
				return serr
			}
			continue
		}

		raw, err := parseObjectNoDuplicateKeys(trimmed)
		if err != nil {
			if serr := sendSimple(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: " + err.Error()}}); serr != nil {
				return serr
			}
			continue
		}

		// Reject hybrid request/response envelopes containing result or error fields.
		if _, hasResult := raw["result"]; hasResult {
			if err := sendSimple(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: hybrid JSON-RPC request/response envelope is not allowed"}}); err != nil {
				return err
			}
			continue
		}
		if _, hasErr := raw["error"]; hasErr {
			if err := sendSimple(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: hybrid JSON-RPC request/response envelope is not allowed"}}); err != nil {
				return err
			}
			continue
		}

		var badTopField string
		var badTopMetaErr error
		for k, v := range raw {
			switch k {
			case "jsonrpc", "id", "method", "params":
			case "_meta":
				if err := validateMetaObject(v); err != nil {
					badTopMetaErr = err
				}
			default:
				if badTopField == "" {
					badTopField = k
				}
			}
		}
		if badTopField != "" {
			if err := sendSimple(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: fmt.Sprintf("invalid request: unexpected top-level field %q", sanitizeDisplayText(badTopField, 64))}}); err != nil {
				return err
			}
			continue
		}
		if badTopMetaErr != nil {
			if err := sendSimple(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: " + badTopMetaErr.Error()}}); err != nil {
				return err
			}
			continue
		}

		var jrpc string
		if rawJrpc, ok := raw["jsonrpc"]; !ok || decodeStrictStringToken(rawJrpc, &jrpc) != nil || jrpc != "2.0" {
			if err := sendSimple(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: jsonrpc must be \"2.0\""}}); err != nil {
				return err
			}
			continue
		}

		var method string
		if rawMethod, ok := raw["method"]; !ok || decodeStrictStringToken(rawMethod, &method) != nil || strings.TrimSpace(method) == "" {
			if err := sendSimple(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: method must be a non-empty string"}}); err != nil {
				return err
			}
			continue
		}

		idRaw, hasID := raw["id"]
		if !hasID {
			// JSON-RPC Notification (no response emitted).
			switch method {
			case "notifications/initialized":
				if p, ok := raw["params"]; ok {
					if validateEmptyObjectParams(p) != nil {
						continue
					}
				}
				if handshakeState == handshakeInitializing {
					handshakeState = handshakeReady
				}
			case "notifications/cancelled":
				if p, ok := raw["params"]; ok {
					if key, ok := parseCancelledNotificationParams(p); ok {
						activeMu.Lock()
						if entry, exists := activeIDs[key]; exists {
							if entry.clientCanceled != nil {
								entry.clientCanceled.Store(true)
							}
							if entry.cancel != nil {
								entry.cancel()
							}
						}
						activeMu.Unlock()
					}
				}
			}
			continue
		}

		idKey, validID := canonicalRequestID(idRaw)
		if !validID {
			if err := sendSimple(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: id must be a valid string or integer"}}); err != nil {
				return err
			}
			continue
		}

		if len(escapeJSONDisplayControls(trimJSONWhitespace(idRaw))) > maxIDWire {
			if err := sendSimple(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: fmt.Sprintf("invalid request: id exceeds %d-byte wire limit", maxIDWire)}}); err != nil {
				return err
			}
			continue
		}

		activeMu.Lock()
		_, dupInflight := activeIDs[idKey]
		activeMu.Unlock()
		if dupInflight {
			if err := sendSimple(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: duplicate in-flight request id"}}); err != nil {
				return err
			}
			continue
		}

		params, hasParams := raw["params"]

		switch method {
		case "initialize":
			if handshakeState != handshakeUninitialized {
				if err := sendSync(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32600, Message: "invalid request: server already initialized"}}, idKey); err != nil {
					return err
				}
				continue
			}
			resp, okInit := handleInitialize(idRaw, version, params, hasParams)
			if okInit {
				handshakeState = handshakeInitializing
			}
			if err := sendSync(resp, idKey); err != nil {
				return err
			}

		case "ping":
			if hasParams {
				if err := validateEmptyObjectParams(params); err != nil {
					if serr := sendSync(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32602, Message: "invalid ping params: " + err.Error()}}, idKey); serr != nil {
						return serr
					}
					continue
				}
			}
			if err := sendSync(rpcResponse{JSONRPC: "2.0", ID: idRaw, Result: map[string]any{}}, idKey); err != nil {
				return err
			}

		case "tools/list":
			if handshakeState != handshakeReady {
				msg := "invalid request: server not initialized"
				if handshakeState == handshakeInitializing {
					msg = "invalid request: server awaiting notifications/initialized"
				}
				if err := sendSync(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32600, Message: msg}}, idKey); err != nil {
					return err
				}
				continue
			}
			if hasParams {
				if err := validateToolsListParams(params); err != nil {
					if serr := sendSync(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32602, Message: "invalid tools/list params: " + err.Error()}}, idKey); serr != nil {
						return serr
					}
					continue
				}
			}
			if err := sendSync(rpcResponse{JSONRPC: "2.0", ID: idRaw, Result: map[string]any{"tools": listTools()}}, idKey); err != nil {
				return err
			}

		case "tools/call":
			if handshakeState != handshakeReady {
				msg := "invalid request: server not initialized"
				if handshakeState == handshakeInitializing {
					msg = "invalid request: server awaiting notifications/initialized"
				}
				if err := sendSync(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32600, Message: msg}}, idKey); err != nil {
					return err
				}
				continue
			}
			if !hasParams {
				if err := sendSync(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32602, Message: "invalid tools/call params: missing params"}}, idKey); err != nil {
					return err
				}
				continue
			}

			reqCtx, cancel := context.WithTimeout(sessionCtx, opts.toolTimeout)
			tok := tokenSeq.Add(1)
			clientCanceled := &atomic.Bool{}

			activeMu.Lock()
			if _, dup := activeIDs[idKey]; dup {
				activeMu.Unlock()
				cancel()
				if err := sendSimple(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: duplicate in-flight request id"}}); err != nil {
					return err
				}
				continue
			}
			if activeToolCalls >= maxInflightToolCalls {
				activeMu.Unlock()
				cancel()
				if err := sendSync(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32000, Message: "server busy: too many concurrent tool calls"}}, idKey); err != nil {
					return err
				}
				continue
			}
			activeIDs[idKey] = activeIDEntry{token: tok, cancel: cancel, clientCanceled: clientCanceled}
			activeToolCalls++
			activeMu.Unlock()

			idCopy := append(json.RawMessage(nil), idRaw...)
			paramsCopy := append(json.RawMessage(nil), params...)

			wg.Add(1)
			go func() {
				defer wg.Done()
				transferred := false
				defer func() {
					cancel()
					activeMu.Lock()
					activeToolCalls--
					if !transferred {
						if cur, exists := activeIDs[idKey]; exists && cur.token == tok {
							delete(activeIDs, idKey)
						}
					}
					activeMu.Unlock()
				}()

				propagateSendErr := func(err error) {
					if err != nil && !clientCanceled.Load() && sessionCtx.Err() == nil && !errors.Is(err, context.Canceled) {
						setWriteErr(err)
						sessionCancel()
					}
				}

				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-reqCtx.Done():
					if !clientCanceled.Load() && sessionCtx.Err() == nil && errors.Is(reqCtx.Err(), context.DeadlineExceeded) {
						if err := sendTracked(toolJSONResponse(idCopy, map[string]any{
							"error": map[string]any{
								"code":    "timeout",
								"message": "tool call timed out waiting for execution slot",
							},
						}, true), true, idKey, tok, clientCanceled); err == nil {
							transferred = true
						} else {
							propagateSendErr(err)
						}
					}
					return
				}

				resp := handleToolCall(reqCtx, client, idCopy, paramsCopy)
				if clientCanceled.Load() || sessionCtx.Err() != nil {
					return
				}
				if errors.Is(reqCtx.Err(), context.DeadlineExceeded) {
					if err := sendTracked(toolJSONResponse(idCopy, map[string]any{
						"error": map[string]any{
							"code":    "timeout",
							"message": "tool call timed out",
						},
					}, true), true, idKey, tok, clientCanceled); err == nil {
						transferred = true
					} else {
						propagateSendErr(err)
					}
					return
				}
				if reqCtx.Err() != nil {
					return
				}
				if err := sendTracked(resp, true, idKey, tok, clientCanceled); err == nil {
					transferred = true
				} else {
					propagateSendErr(err)
				}
			}()

		default:
			if err := sendSync(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32601, Message: fmt.Sprintf("method not found: %s", sanitizeDisplayText(method, 64))}}, idKey); err != nil {
				return err
			}
		}
	}
}

func readFrames(ctx context.Context, r io.Reader, q *ingressQueue) {
	defer q.closeWriter()
	br := bufio.NewReaderSize(r, 64*1024)
	var buf bytes.Buffer

	for {
		buf.Reset()
		tooLarge := false
		for {
			chunk, err := br.ReadSlice('\n')
			if errors.Is(err, bufio.ErrBufferFull) {
				if !tooLarge {
					if buf.Len()+len(chunk) > maxFrameBytes {
						tooLarge = true
						buf.Reset()
					} else {
						buf.Write(chunk)
					}
				}
				continue
			}

			// Exclude trailing LF/CRLF from frame length accounting.
			content := chunk
			if len(content) > 0 && content[len(content)-1] == '\n' {
				content = content[:len(content)-1]
				if len(content) > 0 && content[len(content)-1] == '\r' {
					content = content[:len(content)-1]
				}
			}
			if !tooLarge {
				if buf.Len()+len(content) > maxFrameBytes {
					tooLarge = true
					buf.Reset()
				} else {
					buf.Write(content)
				}
			}
			if err != nil {
				if errors.Is(err, io.EOF) {
					if tooLarge {
						q.push(ctx, readEvent{tooLarge: true})
					} else if buf.Len() > 0 {
						line := append([]byte(nil), buf.Bytes()...)
						q.push(ctx, readEvent{line: line})
					}
					return
				}
				q.push(ctx, readEvent{err: err})
				return
			}
			ev := readEvent{tooLarge: tooLarge}
			if !tooLarge {
				ev.line = append([]byte(nil), buf.Bytes()...)
			}
			if !q.push(ctx, ev) {
				return
			}
			break
		}
	}
}

// --- JSON Validation & Helpers ---

func escapeJSONDisplayControls(raw []byte) []byte {
	var out bytes.Buffer
	out.Grow(len(raw))
	for i := 0; i < len(raw); {
		r, size := utf8.DecodeRune(raw[i:])
		if shouldEscapeDisplayRune(r) {
			fmt.Fprintf(&out, "\\u%04x", r)
		} else {
			out.Write(raw[i : i+size])
		}
		i += size
	}
	return out.Bytes()
}

func shouldEscapeDisplayRune(r rune) bool {
	return r == 0x7f ||
		(r >= 0x80 && r <= 0x9f) ||
		r == 0x061c ||
		r == 0x200e || r == 0x200f ||
		(r >= 0x202a && r <= 0x202e) ||
		(r >= 0x2066 && r <= 0x2069) ||
		r == 0x2028 || r == 0x2029
}

func sanitizeDisplayText(s string, maxRunes int) string {
	var b strings.Builder
	count := 0
	for _, r := range s {
		if r < 0x20 || shouldEscapeDisplayRune(r) {
			continue
		}
		if maxRunes > 0 && count >= maxRunes {
			b.WriteString("...")
			break
		}
		b.WriteRune(r)
		count++
	}
	return b.String()
}

func capErrorMessage(msg string) string {
	s := strings.TrimSpace(msg)
	if utf8.RuneCountInString(s) <= maxErrorMessageRunes {
		return s
	}
	r := []rune(s)
	return string(r[:maxErrorMessageRunes]) + "..."
}

func trimJSONWhitespace(b []byte) []byte {
	start := 0
	for start < len(b) && isJSONWhitespace(b[start]) {
		start++
	}
	end := len(b)
	for end > start && isJSONWhitespace(b[end-1]) {
		end--
	}
	return b[start:end]
}

func isJSONWhitespace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\n'
}

func hasUnpairedSurrogateInJSON(raw []byte) bool {
	inString := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if !inString {
			if c == '"' {
				inString = true
			}
			continue
		}
		if c == '"' {
			inString = false
			continue
		}
		if c != '\\' {
			continue
		}
		if i+1 >= len(raw) {
			return false
		}
		if raw[i+1] != 'u' {
			i++
			continue
		}
		if i+6 > len(raw) {
			return false
		}
		val, ok := parseHex4(raw[i+2 : i+6])
		if !ok {
			return false
		}
		if val >= 0xDC00 && val <= 0xDFFF {
			return true
		}
		if val >= 0xD800 && val <= 0xDBFF {
			if i+12 > len(raw) || raw[i+6] != '\\' || raw[i+7] != 'u' {
				return true
			}
			low, okLow := parseHex4(raw[i+8 : i+12])
			if !okLow || low < 0xDC00 || low > 0xDFFF {
				return true
			}
			i += 11
			continue
		}
		i += 5
	}
	return false
}

func parseHex4(b []byte) (uint16, bool) {
	if len(b) != 4 {
		return 0, false
	}
	var out uint16
	for i := 0; i < 4; i++ {
		c := b[i]
		var d uint16
		switch {
		case c >= '0' && c <= '9':
			d = uint16(c - '0')
		case c >= 'a' && c <= 'f':
			d = uint16(c-'a') + 10
		case c >= 'A' && c <= 'F':
			d = uint16(c-'A') + 10
		default:
			return 0, false
		}
		out = (out << 4) | d
	}
	return out, true
}

type jsonValidateStats struct {
	tokens   int
	members  int
	keyBytes int
}

// validateJSONFrame validates recursive duplicate keys, root-inclusive depth <= 64,
// token/member/key/number caps across the entire JSON value.
func validateJSONFrame(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var stats jsonValidateStats
	if err := validateJSONValue(dec, 0, &stats); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("unexpected trailing JSON tokens")
	}
	return nil
}

func validateJSONValue(dec *json.Decoder, depth int, stats *jsonValidateStats) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	stats.tokens++
	if stats.tokens > maxJSONTotalTokens {
		return errors.New("JSON token limit exceeded")
	}
	switch v := tok.(type) {
	case json.Number:
		if len(v) > maxJSONNumberBytes {
			return errors.New("JSON number token exceeds length limit")
		}
		return nil
	case json.Delim:
		switch v {
		case '{':
			if depth+1 > maxJSONValidationDepth {
				return errors.New("JSON nesting depth exceeded")
			}
			seen := make(map[string]struct{})
			for dec.More() {
				keyTok, err := dec.Token()
				if err != nil {
					return err
				}
				stats.tokens++
				if stats.tokens > maxJSONTotalTokens {
					return errors.New("JSON token limit exceeded")
				}
				key, ok := keyTok.(string)
				if !ok {
					return errors.New("expected JSON string key")
				}
				if len(key) > maxJSONKeyBytes {
					return errors.New("JSON object key exceeds length limit")
				}
				stats.keyBytes += len(key)
				if stats.keyBytes > maxJSONAggregateKeyBytes {
					return errors.New("aggregate JSON key size exceeded")
				}
				if _, dup := seen[key]; dup {
					return fmt.Errorf("duplicate key %q", sanitizeDisplayText(key, 64))
				}
				seen[key] = struct{}{}
				if len(seen) > maxJSONObjectKeys {
					return errors.New("JSON object key count limit exceeded")
				}
				stats.members++
				if stats.members > maxJSONTotalMembers {
					return errors.New("total JSON member limit exceeded")
				}
				if err := validateJSONValue(dec, depth+1, stats); err != nil {
					return err
				}
			}
			endTok, err := dec.Token()
			if err != nil {
				return err
			}
			if endDelim, ok := endTok.(json.Delim); !ok || endDelim != '}' {
				return errors.New("unterminated JSON object")
			}
			return nil
		case '[':
			if depth+1 > maxJSONValidationDepth {
				return errors.New("JSON nesting depth exceeded")
			}
			for dec.More() {
				if err := validateJSONValue(dec, depth+1, stats); err != nil {
					return err
				}
			}
			endTok, err := dec.Token()
			if err != nil {
				return err
			}
			if endDelim, ok := endTok.(json.Delim); !ok || endDelim != ']' {
				return errors.New("unterminated JSON array")
			}
			return nil
		default:
			return errors.New("unexpected JSON delimiter")
		}
	default:
		return nil
	}
}

func decodeStrictStringToken(raw json.RawMessage, dst *string) error {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return errors.New("expected JSON string")
	}
	if hasUnpairedSurrogateInJSON(trimmed) {
		return errors.New("string contains unpaired UTF-16 surrogate escape")
	}
	return json.Unmarshal(trimmed, dst)
}

func canonicalRequestID(raw json.RawMessage) (string, bool) {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", false
	}
	if trimmed[0] == '"' {
		var s string
		if err := decodeStrictStringToken(trimmed, &s); err != nil {
			return "", false
		}
		return "s:" + s, true
	}
	if (trimmed[0] >= '0' && trimmed[0] <= '9') || trimmed[0] == '-' {
		n, err := prtr.ParseExactJSONInt64(trimmed)
		if err != nil {
			return "", false
		}
		return "n:" + strconv.FormatInt(n, 10), true
	}
	return "", false
}

func parseObjectNoDuplicateKeys(raw []byte) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return nil, errors.New("expected JSON object")
	}
	fields := make(map[string]json.RawMessage)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, errors.New("expected string key")
		}
		if _, exists := fields[key]; exists {
			return nil, fmt.Errorf("duplicate key %q", sanitizeDisplayText(key, 64))
		}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil, err
		}
		fields[key] = val
	}
	endTok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if delim, ok := endTok.(json.Delim); !ok || delim != '}' {
		return nil, errors.New("unterminated JSON object")
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, errors.New("unexpected trailing tokens")
	}
	return fields, nil
}

func validateMetaObject(raw json.RawMessage) error {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("_meta must be a JSON object")
	}
	_, err := parseObjectNoDuplicateKeys(trimmed)
	return err
}

func validateEmptyObjectParams(raw json.RawMessage) error {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("params must be a JSON object")
	}
	fields, err := parseObjectNoDuplicateKeys(trimmed)
	if err != nil {
		return err
	}
	for k, v := range fields {
		if k == "_meta" {
			if err := validateMetaObject(v); err != nil {
				return err
			}
			continue
		}
		return fmt.Errorf("unexpected parameter %q", sanitizeDisplayText(k, 64))
	}
	return nil
}

func validateToolsListParams(raw json.RawMessage) error {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("params must be a JSON object")
	}
	fields, err := parseObjectNoDuplicateKeys(trimmed)
	if err != nil {
		return err
	}
	for k, v := range fields {
		switch k {
		case "_meta":
			if err := validateMetaObject(v); err != nil {
				return err
			}
		case "cursor":
			var s string
			if err := decodeStrictStringToken(v, &s); err != nil {
				return errors.New("cursor must be a string")
			}
		default:
			return fmt.Errorf("unexpected parameter %q", sanitizeDisplayText(k, 64))
		}
	}
	return nil
}

func parseCancelledNotificationParams(raw json.RawMessage) (string, bool) {
	trimmed := trimJSONWhitespace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return "", false
	}
	fields, err := parseObjectNoDuplicateKeys(trimmed)
	if err != nil {
		return "", false
	}
	var reqIDRaw json.RawMessage
	var hasReqID bool
	for k, v := range fields {
		switch k {
		case "requestId":
			reqIDRaw = v
			hasReqID = true
		case "reason":
			var s string
			if err := decodeStrictStringToken(v, &s); err != nil {
				return "", false
			}
		case "_meta":
			if err := validateMetaObject(v); err != nil {
				return "", false
			}
		default:
			return "", false
		}
	}
	if !hasReqID {
		return "", false
	}
	return canonicalRequestID(reqIDRaw)
}

func handleInitialize(id json.RawMessage, version string, params json.RawMessage, hasParams bool) (rpcResponse, bool) {
	negotiated := defaultProtocolVersion
	if !hasParams {
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      id,
			Error:   &rpcError{Code: -32602, Message: "invalid initialize params: missing params"},
		}, false
	}
	fields, err := parseObjectNoDuplicateKeys(trimJSONWhitespace(params))
	if err != nil {
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      id,
			Error:   &rpcError{Code: -32602, Message: "invalid initialize params: " + err.Error()},
		}, false
	}
	var clientProto string
	for k, v := range fields {
		switch k {
		case "protocolVersion":
			if err := decodeStrictStringToken(v, &clientProto); err != nil || strings.TrimSpace(clientProto) == "" {
				return rpcResponse{
					JSONRPC: "2.0",
					ID:      id,
					Error:   &rpcError{Code: -32602, Message: "invalid initialize params: protocolVersion must be a non-empty string"},
				}, false
			}
			if supportedProtocolVersions[clientProto] {
				negotiated = clientProto
			}
		case "capabilities":
			if len(trimJSONWhitespace(v)) == 0 || trimJSONWhitespace(v)[0] != '{' {
				return rpcResponse{
					JSONRPC: "2.0",
					ID:      id,
					Error:   &rpcError{Code: -32602, Message: "invalid initialize params: capabilities must be a JSON object"},
				}, false
			}
		case "clientInfo":
			ci, err := parseObjectNoDuplicateKeys(trimJSONWhitespace(v))
			if err != nil {
				return rpcResponse{
					JSONRPC: "2.0",
					ID:      id,
					Error:   &rpcError{Code: -32602, Message: "invalid initialize params: clientInfo must be a JSON object"},
				}, false
			}
			for _, key := range []string{"name", "version"} {
				var s string
				if err := decodeStrictStringToken(ci[key], &s); err != nil || strings.TrimSpace(s) == "" {
					return rpcResponse{
						JSONRPC: "2.0",
						ID:      id,
						Error:   &rpcError{Code: -32602, Message: fmt.Sprintf("invalid initialize params: clientInfo.%s must be a non-empty string", key)},
					}, false
				}
			}
		case "_meta":
			if err := validateMetaObject(v); err != nil {
				return rpcResponse{
					JSONRPC: "2.0",
					ID:      id,
					Error:   &rpcError{Code: -32602, Message: "invalid initialize params: " + err.Error()},
				}, false
			}
		default:
			return rpcResponse{
				JSONRPC: "2.0",
				ID:      id,
				Error:   &rpcError{Code: -32602, Message: fmt.Sprintf("invalid initialize params: unexpected field %q", sanitizeDisplayText(k, 64))},
			}, false
		}
	}
	for _, key := range []string{"protocolVersion", "capabilities", "clientInfo"} {
		if _, ok := fields[key]; !ok {
			return rpcResponse{
				JSONRPC: "2.0",
				ID:      id,
				Error:   &rpcError{Code: -32602, Message: "invalid initialize params: missing " + key},
			}, false
		}
	}

	return rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result: map[string]any{
			"protocolVersion": negotiated,
			"capabilities": map[string]any{
				"tools": map[string]any{"listChanged": false},
			},
			"serverInfo": map[string]any{
				"name":    "prtr-cli",
				"version": version,
			},
			"instructions": "Read-only access to PRTR-España (MITECO): industrial facilities, pollutant emissions (kg/year) and waste transfers (tonnes/year). Cite the source: " + prtr.Attribution + ", " + prtr.LegalNoticeURL + ". Files up to 2016 are limited by reporting thresholds (per value for emissions, per facility and year for waste) and are not comparable with 2017 and later. There are no coordinates. Read the warnings of every result.",
		},
	}, true
}

// --- Read-only tools ---

// tool couples a definition with its handler, so the list and the dispatcher cannot drift.
type tool struct {
	name        string
	description string
	properties  map[string]any
	required    []string
	call        func(ctx context.Context, client *prtr.Client, args *toolArgs) (any, error)
}

func stringProperty(description string) map[string]any {
	return map[string]any{"type": "string", "minLength": 1, "maxLength": prtr.MaxFilterLen, "description": description}
}

func enumProperty(values []string, description string) map[string]any {
	return map[string]any{"type": "string", "enum": values, "description": description}
}

func yearProperty(first int) map[string]any {
	return map[string]any{
		"type": "integer", "minimum": first, "maximum": 2100,
		"description": fmt.Sprintf("Year from %d. Omit it for the newest published file. Years up to 2016 are not comparable with later ones.", first),
	}
}

func facilityProperty() map[string]any {
	return map[string]any{
		"type": "string", "pattern": "^[1-9][0-9]{0,7}$",
		"description": "PRTR facility code, the 'code' returned by prtr_search_facilities.",
	}
}

func provinceProperty() map[string]any {
	return stringProperty("Province name, in Spanish or its co-official name (e.g. 'A Coruña', 'Bizkaia').")
}

// withPaging adds the limit and offset arguments to a property set.
func withPaging(props map[string]any) map[string]any {
	props["limit"] = map[string]any{
		"type": "integer", "minimum": 1, "maximum": prtr.MaxMCPLimit, "default": prtr.DefaultMCPLimit,
		"description": "Rows to return.",
	}
	props["offset"] = map[string]any{
		"type": "integer", "minimum": 0, "maximum": prtr.MaxOffset, "default": 0,
		"description": "Rows to skip. 'truncated' tells whether more rows remain.",
	}
	return props
}

var tools = []tool{
	{
		name:        "prtr_search_facilities",
		description: "Search the current register of industrial facilities in Spain (PRTR-España, MITECO) by text, province, region, municipality, or CNAE activity. Sorted by facility code. No coordinates are available.",
		properties: withPaging(map[string]any{
			"query":        stringProperty("Words in the name, parent company, activity, or address. Ignores case and accents."),
			"province":     provinceProperty(),
			"region":       stringProperty("Autonomous community (e.g. 'Cataluña')."),
			"municipality": stringProperty("Whole words of the municipality name (e.g. 'El Ejido')."),
			"cnae": map[string]any{
				"type": "string", "pattern": "^[0-9]{2}(\\.?[0-9]{1,2})?$",
				"description": "CNAE-2009 code or prefix (e.g. '20' or '20.14').",
			},
		}),
		call: func(ctx context.Context, client *prtr.Client, args *toolArgs) (any, error) {
			f := prtr.FacilityFilter{
				Query: args.text("query"), Province: args.text("province"), Region: args.text("region"),
				Municipality: args.text("municipality"), CNAE: args.text("cnae"),
			}
			f.Limit, f.Offset = args.paging()
			if args.err != nil {
				return nil, args.err
			}
			return client.SearchFacilities(ctx, f)
		},
	},
	{
		name:        "prtr_get_facility",
		description: "Get one industrial facility of the current PRTR-España register by its code.",
		properties:  map[string]any{"code": facilityProperty()},
		required:    []string{"code"},
		call: func(ctx context.Context, client *prtr.Client, args *toolArgs) (any, error) {
			code := args.text("code")
			if args.err != nil {
				return nil, args.err
			}
			return client.GetFacility(ctx, code)
		},
	},
	{
		name:        "prtr_query_emissions",
		description: "Query pollutant releases of industrial facilities in one year, in kg, largest first. With 'pollutant', 'pollutant_totals' adds up all matching rows, not only the returned page.",
		properties: withPaging(map[string]any{
			"year":      yearProperty(prtr.FirstEmissionsYear),
			"pollutant": stringProperty("Symbol (CO2, NOx, PM10), full Spanish name, or the start of its words. Use prtr_list_pollutants for the names in use."),
			"medium":    enumProperty(prtr.Media, "Receiving medium. 'wastewater' is sent to an external treatment plant or sewer."),
			"facility":  facilityProperty(),
			"name":      stringProperty("Words in the facility name."),
			"province":  provinceProperty(),
		}),
		call: func(ctx context.Context, client *prtr.Client, args *toolArgs) (any, error) {
			f := prtr.EmissionFilter{
				Year: args.year(prtr.FirstEmissionsYear), Pollutant: args.text("pollutant"), Medium: args.text("medium"),
				Facility: args.text("facility"), Name: args.text("name"), Province: args.text("province"),
			}
			f.Limit, f.Offset = args.paging()
			if args.err != nil {
				return nil, args.err
			}
			return client.QueryEmissions(ctx, f)
		},
	},
	{
		name:        "prtr_query_waste",
		description: "Query off-site waste transfers of industrial facilities in one year, in tonnes, largest first. 'total_tonnes' adds up all matching rows. The source labels only hazardous waste sent within Spain ('hazardous_within_spain'); do not report 'unlabelled' rows as non-hazardous. Recipient names are reported for cross-border movements of hazardous waste (Royal Decree 508/2007, art. 3.1.b), so to cover all hazardous waste query 'named_recipient' as well as 'hazardous_within_spain'.",
		properties: withPaging(map[string]any{
			"year": yearProperty(prtr.FirstWasteYear),
			"waste_code": map[string]any{
				"type": "string", "pattern": "^[0-9]{2}( ?[0-9]{2}){0,3}\\*?$",
				"description": "European List of Waste code or prefix (e.g. '03', '0303', '03 03 07').",
			},
			"treatment": map[string]any{
				"type": "string", "pattern": "^[RrDd]([0-9]{1,2}|[0-9]{4})?$",
				"description": "'R' (recovery), 'D' (disposal), or an operation such as 'R13' or 'R1301'.",
			},
			"label":    enumProperty(prtr.WasteLabels, "How the source labels the recipient. 'hazardous_within_spain': hazardous waste sent within Spain. 'named_recipient': a recipient is named, which the law requires for cross-border movements of hazardous waste. 'unlabelled': the source says nothing."),
			"facility": facilityProperty(),
			"name":     stringProperty("Words in the facility name."),
			"province": provinceProperty(),
		}),
		call: func(ctx context.Context, client *prtr.Client, args *toolArgs) (any, error) {
			f := prtr.WasteFilter{
				Year: args.year(prtr.FirstWasteYear), WasteCode: args.text("waste_code"), Treatment: args.text("treatment"),
				Label: args.text("label"), Facility: args.text("facility"), Name: args.text("name"), Province: args.text("province"),
			}
			f.Limit, f.Offset = args.paging()
			if args.err != nil {
				return nil, args.err
			}
			return client.QueryWaste(ctx, f)
		},
	},
	{
		name:        "prtr_list_pollutants",
		description: "List the pollutants reported in one year, by name, with record counts and total kg.",
		properties: withPaging(map[string]any{
			"year":  yearProperty(prtr.FirstEmissionsYear),
			"query": stringProperty("Words in the pollutant name."),
		}),
		call: func(ctx context.Context, client *prtr.Client, args *toolArgs) (any, error) {
			f := prtr.PollutantFilter{Year: args.year(prtr.FirstEmissionsYear), Query: args.text("query")}
			f.Limit, f.Offset = args.paging()
			if args.err != nil {
				return nil, args.err
			}
			return client.ListPollutants(ctx, f)
		},
	},
}

func listTools() []toolDefinition {
	defs := make([]toolDefinition, len(tools))
	for i, t := range tools {
		schema := map[string]any{"type": "object", "additionalProperties": false, "properties": t.properties}
		if len(t.required) > 0 {
			schema["required"] = t.required
		}
		defs[i] = toolDefinition{
			Name: t.name, Description: t.description, InputSchema: schema,
			Annotations: toolAnnotations{ReadOnlyHint: true, DestructiveHint: false, IdempotentHint: true, OpenWorldHint: true},
		}
	}
	return defs
}

// toolArgs reads validated arguments and keeps the first error.
type toolArgs struct {
	raw map[string]json.RawMessage
	err error
}

// newToolArgs rejects unknown and missing arguments.
func newToolArgs(t *tool, raw map[string]json.RawMessage) *toolArgs {
	a := &toolArgs{raw: raw}
	for name := range raw {
		if _, ok := t.properties[name]; !ok {
			a.fail("unexpected argument %q", sanitizeDisplayText(name, 64))
		}
	}
	for _, name := range t.required {
		if _, ok := raw[name]; !ok {
			a.fail("missing argument %q", name)
		}
	}
	return a
}

func (a *toolArgs) fail(format string, args ...any) {
	if a.err == nil {
		a.err = &prtr.ValidationError{Message: fmt.Sprintf(format, args...)}
	}
}

func (a *toolArgs) text(name string) string {
	raw, ok := a.raw[name]
	if !ok {
		return ""
	}
	var s string
	if err := decodeStrictStringToken(raw, &s); err != nil {
		a.fail("argument %q must be a string", name)
		return ""
	}
	clean, err := prtr.ValidateFilterText(name, s)
	if err != nil && a.err == nil {
		a.err = err
	}
	return clean
}

func (a *toolArgs) integer(name string, fallback, lowest, highest int) int {
	raw, ok := a.raw[name]
	if !ok {
		return fallback
	}
	n, err := prtr.ParseExactJSONInt64(raw)
	if err != nil {
		a.fail("argument %q must be an exact integer", name)
		return fallback
	}
	if n < int64(lowest) || n > int64(highest) {
		a.fail("argument %q must be between %d and %d", name, lowest, highest)
		return fallback
	}
	return int(n)
}

// year returns 0, meaning the newest published file, when the argument is absent.
func (a *toolArgs) year(first int) int { return a.integer("year", 0, first, 2100) }

func (a *toolArgs) paging() (limit, offset int) {
	return a.integer("limit", prtr.DefaultMCPLimit, 1, prtr.MaxMCPLimit), a.integer("offset", 0, 0, prtr.MaxOffset)
}

func toolJSONResponse(id json.RawMessage, payload any, isError bool) rpcResponse {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(payload); err != nil {
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      id,
			Error:   &rpcError{Code: -32603, Message: "failed to encode tool payload"},
		}
	}
	text := strings.TrimSuffix(buf.String(), "\n")
	return rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result: toolCallResult{
			Content: []toolContent{{Type: "text", Text: text}},
			IsError: isError,
		},
	}
}

func toolErrorResponse(id json.RawMessage, err error) rpcResponse {
	code := "upstream_error"
	var statusCode int
	var retryAfter string
	var msg string

	var ve *prtr.ValidationError
	var nf *prtr.NotFoundError
	var fe *prtr.FormatError
	var ue *prtr.UpstreamError
	switch {
	case errors.As(err, &ve):
		code = "validation_error"
		msg = prtr.RedactSensitive(ve.Message)
	case errors.As(err, &nf):
		code = "not_found"
		statusCode = nf.StatusCode
		msg = prtr.RedactSensitive(nf.Message)
	case errors.As(err, &fe):
		code = "data_format_error"
		msg = prtr.RedactSensitive(fe.Message)
	case errors.As(err, &ue):
		if ue.Blocked {
			code = "upstream_blocked"
		}
		statusCode = ue.StatusCode
		retryAfter = prtr.RedactSensitive(ue.RetryAfter)
		msg = prtr.RedactSensitive(ue.Message)
	case errors.Is(err, context.DeadlineExceeded):
		code = "timeout"
		msg = "tool call timed out"
	case errors.Is(err, context.Canceled):
		code = "canceled"
		msg = "tool call canceled"
	default:
		msg = prtr.RedactSensitive(err.Error())
	}

	errObj := map[string]any{
		"code":    code,
		"message": capErrorMessage(msg),
	}
	if statusCode > 0 {
		errObj["status_code"] = statusCode
	}
	if retryAfter != "" {
		errObj["retry_after"] = retryAfter
	}
	return toolJSONResponse(id, map[string]any{"error": errObj}, true)
}

func handleToolCall(ctx context.Context, client *prtr.Client, id json.RawMessage, params json.RawMessage) rpcResponse {
	fields, err := parseObjectNoDuplicateKeys(trimJSONWhitespace(params))
	if err != nil {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid tools/call params: " + err.Error()}}
	}
	var toolName string
	var argsRaw json.RawMessage
	var hasArgs bool
	for k, v := range fields {
		switch k {
		case "name":
			if err := decodeStrictStringToken(v, &toolName); err != nil || strings.TrimSpace(toolName) == "" {
				return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid tools/call params: name must be a non-empty string"}}
			}
		case "arguments":
			argsRaw = v
			hasArgs = true
		case "_meta":
			if err := validateMetaObject(v); err != nil {
				return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid tools/call params: " + err.Error()}}
			}
		default:
			return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: fmt.Sprintf("invalid tools/call params: unexpected field %q", sanitizeDisplayText(k, 64))}}
		}
	}
	if toolName == "" {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid tools/call params: missing name"}}
	}

	args := map[string]json.RawMessage{}
	if hasArgs {
		trimmedArgs := trimJSONWhitespace(argsRaw)
		if len(trimmedArgs) == 0 || trimmedArgs[0] != '{' {
			return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid tools/call params: arguments must be a JSON object"}}
		}
		parsedArgs, err := parseObjectNoDuplicateKeys(trimmedArgs)
		if err != nil {
			return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid tools/call arguments: " + err.Error()}}
		}
		args = parsedArgs
	}

	for i := range tools {
		if tools[i].name != toolName {
			continue
		}
		toolInput := newToolArgs(&tools[i], args)
		if toolInput.err != nil {
			return toolErrorResponse(id, toolInput.err)
		}
		result, err := tools[i].call(ctx, client, toolInput)
		if err != nil {
			return toolErrorResponse(id, err)
		}
		return toolJSONResponse(id, result, false)
	}
	return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: fmt.Sprintf("unknown tool: %s", sanitizeDisplayText(toolName, 64))}}
}
