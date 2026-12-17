package dispatcher

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDispatcherRoutesRegisteredMethod(t *testing.T) {
	d := New()
	d.Register("echo", func(_ context.Context, params json.RawMessage) (any, error) {
		var s string
		if err := json.Unmarshal(params, &s); err != nil {
			return nil, err
		}
		return s, nil
	})

	in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"echo","params":"hi"}` + "\n")
	var out bytes.Buffer
	if err := d.Serve(context.Background(), in, &out); err != nil {
		t.Fatalf("Serve: %v", err)
	}

	got := strings.TrimSpace(out.String())
	want := `{"jsonrpc":"2.0","id":1,"result":"hi"}`
	if got != want {
		t.Fatalf("response mismatch:\n got=%s\nwant=%s", got, want)
	}
}

func TestDispatcherUnknownMethod(t *testing.T) {
	d := New()
	in := strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":"nope"}` + "\n")
	var out bytes.Buffer
	if err := d.Serve(context.Background(), in, &out); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	if !strings.Contains(out.String(), `"code":-32601`) {
		t.Fatalf("expected method-not-found, got: %s", out.String())
	}
}

func TestDispatcherMalformedJSON(t *testing.T) {
	d := New()
	in := strings.NewReader("not json\n")
	var out bytes.Buffer
	if err := d.Serve(context.Background(), in, &out); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	if !strings.Contains(out.String(), `"code":-32700`) {
		t.Fatalf("expected parse-error, got: %s", out.String())
	}
}

func TestOversizedRequestIsDrained(t *testing.T) {
	var out bytes.Buffer
	in := strings.NewReader(strings.Repeat("x", maxRequestBytes+1) + `{"jsonrpc":"2.0","id":9,"method":"ignored"}` + "\n" + `{"jsonrpc":"2.0","id":2,"method":"unknown"}`)
	require.NoError(t, New().Serve(t.Context(), in, &out))
	require.Contains(t, out.String(), "request exceeds")
	require.Contains(t, out.String(), `"id":2`)
	require.NotContains(t, out.String(), `"id":9`)
	require.Equal(t, 2, strings.Count(out.String(), "\n"))
}

func TestOversizedRequestReturnsItsOwnID(t *testing.T) {
	for _, id := range []string{`1024`, `"request-3"`} {
		var out bytes.Buffer
		body := `{"jsonrpc":"2.0","id":` + id + `,"method":"rules.replaceAll","params":{"id":1,"data":"` + strings.Repeat("a", maxRequestBytes) + `"}}`
		require.NoError(t, New().Serve(t.Context(), strings.NewReader(body), &out))
		var response Response
		require.NoError(t, json.Unmarshal(out.Bytes(), &response))
		require.Equal(t, id, string(response.ID))
		require.Equal(t, CodeInvalidRequest, response.Error.Code)
	}
}

func TestCancelStopsBlockedReadAndHandler(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	d := New()
	r, w := io.Pipe()
	defer w.Close()
	started := make(chan struct{})
	d.Register("wait", func(ctx context.Context, _ json.RawMessage) (any, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	done := make(chan error, 1)
	go func() { done <- d.Serve(ctx, r, io.Discard) }()
	_, err := io.WriteString(w, `{"jsonrpc":"2.0","id":1,"method":"wait"}`+"\n")
	require.NoError(t, err)
	<-started
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("cancellation did not interrupt the read loop")
	}
}

func TestCancelReturnsWhenStdinCannotBeInterrupted(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r, w := io.Pipe()
	defer w.Close()
	defer r.Close()
	done := make(chan error, 1)
	go func() { done <- New().Serve(ctx, struct{ io.Reader }{r}, io.Discard) }()
	_, err := io.WriteString(w, `{"jsonrpc":"2.0"`)
	require.NoError(t, err)
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("Serve blocked on a partial command after cancellation")
	}
}

// syncBuffer is a concurrency-safe io.Writer standing in for the bridge's
// lockedWriter (cmd/itgray-bridge/main.go), which already serializes writes
// so concurrent handlers can't interleave their response lines.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

// A slow handler must not block unrelated requests behind it. subs.syncOne
// holds the handler for a full 30s HTTP fetch; while Serve ran one request at
// a time, a second sync (or any rules.list / servers.list) simply waited for
// it to finish. Both handlers must be in flight simultaneously.
func TestServeRunsHandlersConcurrently(t *testing.T) {
	const n = 2
	d := New()
	entered := make(chan struct{}, n)
	release := make(chan struct{})
	d.Register("slow", func(_ context.Context, _ json.RawMessage) (any, error) {
		entered <- struct{}{}
		<-release
		return "done", nil
	})

	in := strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"slow"}` + "\n" +
			`{"jsonrpc":"2.0","id":2,"method":"slow"}` + "\n")
	out := &syncBuffer{}
	served := make(chan error, 1)
	go func() { served <- d.Serve(context.Background(), in, out) }()

	// Every handler must enter before any of them is allowed to return.
	// Serialized dispatch can only ever get one in, so this times out.
	for i := range n {
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatalf("only %d of %d handlers were in flight: Serve is serializing requests", i, n)
		}
	}
	close(release)

	select {
	case err := <-served:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not return after handlers finished")
	}

	// Serve must not return before every in-flight response has been written,
	// otherwise the bridge exits with answers still pending.
	got := out.String()
	require.Contains(t, got, `"id":1`)
	require.Contains(t, got, `"id":2`)
}

func TestDispatcher_ObserverInvoked(t *testing.T) {
	d := New()
	d.Register("ping", func(_ context.Context, _ json.RawMessage) (any, error) {
		return "pong", nil
	})
	d.Register("boom", func(_ context.Context, _ json.RawMessage) (any, error) {
		return nil, errors.New("kaboom")
	})
	// Serve dispatches concurrently, so the Observer is called from handler
	// goroutines in completion order — guard the recorded state and assert per
	// method rather than on whichever call happened to land last.
	var mu sync.Mutex
	errByMethod := map[string]error{}
	d.Observer = func(method string, _ json.RawMessage, err error, _ time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		errByMethod[method] = err
	}
	in := strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"ping"}` + "\n" +
			`{"jsonrpc":"2.0","id":2,"method":"boom"}` + "\n")
	out := &syncBuffer{}
	require.NoError(t, d.Serve(context.Background(), in, out))

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, errByMethod, 2)
	require.NoError(t, errByMethod["ping"])
	require.Error(t, errByMethod["boom"])
}
