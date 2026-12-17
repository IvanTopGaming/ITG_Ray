package dispatcher

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"time"
)

// Handler implements one JSON-RPC method. Receives parsed params; returns
// the result value (encoded into Response.Result) or an error. If the error
// is *Error it's returned verbatim; otherwise it's wrapped as Internal.
type Handler func(ctx context.Context, params json.RawMessage) (any, error)

// maxConcurrentRequests caps how many handlers may run at once. Requests
// beyond it queue at the read loop (backpressure) rather than spawning
// unbounded goroutines. Generous on purpose: the only client is our own UI,
// and the slow methods (subs.syncOne at up to 30s per fetch) must not starve
// quick ones like rules.list.
const maxConcurrentRequests = 32
const maxRequestBytes = 1 << 20

// Dispatcher serves JSON-RPC requests from a Reader to a Writer. Safe for
// concurrent registration before Serve is called. Serve runs handlers
// concurrently (up to maxConcurrentRequests): responses carry the request id,
// so the client matches them without relying on arrival order, and a slow
// method must not hold up everything queued behind it.
//
// Handlers therefore must be safe to call concurrently. Today they are: the
// chain controller, the rules service, the config store and the log buffer
// each hold their own lock, and the two unsynchronized read-modify-write
// paths (servers.json / subscriptions.json) are serialized by the shared
// bindings.StoreLock.
type Dispatcher struct {
	mu       sync.RWMutex
	handlers map[string]Handler
	// Observer, when set, is called once per handled request. It runs on the
	// handler's goroutine, so it must be safe for concurrent use.
	Observer func(method string, params json.RawMessage, err error, dur time.Duration)
}

// New returns a Dispatcher with an empty handler map.
func New() *Dispatcher {
	return &Dispatcher{handlers: make(map[string]Handler)}
}

// Register associates method with a handler. Panics if method is already
// registered (a programming error caught at startup).
func (d *Dispatcher) Register(method string, h Handler) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, dup := d.handlers[method]; dup {
		panic("dispatcher: duplicate method " + method)
	}
	d.handlers[method] = h
}

type inputLine struct {
	data        []byte
	oversizedID json.RawMessage
	err         error
}

func readInput(ctx context.Context, r io.Reader, lines chan<- inputLine) {
	defer close(lines)
	reader := bufio.NewReaderSize(r, maxRequestBytes+1)
	for ctx.Err() == nil {
		line, err := reader.ReadSlice('\n')
		var input inputLine
		if errors.Is(err, bufio.ErrBufferFull) {
			input.oversizedID = requestIDFromPrefix(line)
			for errors.Is(err, bufio.ErrBufferFull) && ctx.Err() == nil {
				_, err = reader.ReadSlice('\n')
			}
		} else {
			input.data = bytes.Clone(bytes.TrimSuffix(line, []byte{'\n'}))
		}
		if err != nil && !errors.Is(err, io.EOF) {
			input.err = err
		}
		if len(input.data) > 0 || input.oversizedID != nil || input.err != nil {
			select {
			case <-ctx.Done():
				return
			case lines <- input:
			}
		}
		if err != nil {
			return
		}
	}
}

// Serve reads newline-delimited JSON-RPC requests from r and dispatches each
// to its handler in its own goroutine, writing responses to w as they finish.
// Returns nil on EOF, once every in-flight handler has completed and its
// response has been written. Returns the underlying read error on non-EOF
// failure, or the first response-write error. Each line is one Request;
// malformed JSON produces a parse-error Response with id null per JSON-RPC
// spec.
//
// Responses are emitted in completion order, not request order — the id in
// each Response is what pairs it with its request.
func (d *Dispatcher) Serve(ctx context.Context, r io.Reader, w io.Writer) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if closer, ok := r.(io.Closer); ok {
		stop := context.AfterFunc(ctx, func() { _ = closer.Close() })
		defer stop()
	}
	lines := make(chan inputLine)
	go readInput(ctx, r, lines)
	enc := json.NewEncoder(w)

	var (
		wg    sync.WaitGroup
		encMu sync.Mutex // guards enc and writeErr
		// writeErr holds the first failed response write (a closed stdout,
		// typically). The read loop stops at the next line so the bridge
		// winds down instead of spinning on a dead pipe.
		writeErr error
	)
	sem := make(chan struct{}, maxConcurrentRequests)

	var readErr error
loop:
	for ctx.Err() == nil {
		var input inputLine
		select {
		case <-ctx.Done():
			break loop
		case next, ok := <-lines:
			if !ok || ctx.Err() != nil {
				break loop
			}
			input = next
		}
		if input.err != nil {
			readErr = input.err
			cancel()
			break
		}
		select {
		case <-ctx.Done():
			break loop
		case sem <- struct{}{}:
		}
		wg.Go(func() {
			defer func() { <-sem }()
			var resp *Response
			if input.oversizedID != nil {
				resp = &Response{JSONRPC: JSONRPCVersion, ID: input.oversizedID, Error: &Error{Code: CodeInvalidRequest, Message: "request exceeds 1 MiB"}}
			} else {
				resp = d.handle(ctx, input.data)
			}
			if resp == nil { // notification — no response
				return
			}
			encMu.Lock()
			defer encMu.Unlock()
			if writeErr != nil || ctx.Err() != nil {
				return
			}
			if err := enc.Encode(resp); err != nil {
				writeErr = err
				cancel()
			}
		})
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			return ctx.Err()
		}
	case <-time.After(5 * time.Second):
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			return context.DeadlineExceeded
		}
	}
	return errors.Join(writeErr, readErr)
}

func requestIDFromPrefix(line []byte) json.RawMessage {
	unknown := json.RawMessage("null")
	d := json.NewDecoder(bytes.NewReader(line))
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return unknown
	}
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return unknown
		}
		var raw json.RawMessage
		if d.Decode(&raw) != nil {
			return unknown
		}
		if key == "id" {
			rest := bytes.TrimSpace(line[d.InputOffset():])
			if len(rest) == 0 || rest[0] != ',' && rest[0] != '}' {
				return unknown
			}
			if raw[0] == '"' || raw[0] == '-' || raw[0] >= '0' && raw[0] <= '9' {
				return raw
			}
			return unknown
		}
	}
	return unknown
}

func (d *Dispatcher) handle(ctx context.Context, line []byte) *Response {
	var req Request
	if err := json.Unmarshal(line, &req); err != nil {
		return &Response{
			JSONRPC: JSONRPCVersion,
			ID:      json.RawMessage("null"),
			Error:   &Error{Code: CodeParseError, Message: "invalid JSON"},
		}
	}
	if req.JSONRPC != JSONRPCVersion {
		return &Response{
			JSONRPC: JSONRPCVersion,
			ID:      req.ID,
			Error:   &Error{Code: CodeInvalidRequest, Message: "bad jsonrpc version"},
		}
	}
	if req.ID == nil { // notification from main — ignored
		return nil
	}
	d.mu.RLock()
	h, ok := d.handlers[req.Method]
	d.mu.RUnlock()
	if !ok {
		return &Response{
			JSONRPC: JSONRPCVersion,
			ID:      req.ID,
			Error:   &Error{Code: CodeMethodNotFound, Message: "method not found: " + req.Method},
		}
	}
	start := time.Now()
	result, err := h(ctx, req.Params)
	if d.Observer != nil {
		d.Observer(req.Method, req.Params, err, time.Since(start))
	}
	if err != nil {
		var jerr *Error
		if errors.As(err, &jerr) {
			return &Response{JSONRPC: JSONRPCVersion, ID: req.ID, Error: jerr}
		}
		return &Response{
			JSONRPC: JSONRPCVersion,
			ID:      req.ID,
			Error:   &Error{Code: CodeInternal, Message: err.Error()},
		}
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return &Response{
			JSONRPC: JSONRPCVersion,
			ID:      req.ID,
			Error:   &Error{Code: CodeInternal, Message: "marshal result: " + err.Error()},
		}
	}
	return &Response{JSONRPC: JSONRPCVersion, ID: req.ID, Result: raw}
}

// Error implements the error interface so handlers can return *Error directly.
func (e *Error) Error() string { return e.Message }
