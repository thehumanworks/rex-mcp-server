package events

import (
	"context"
	"io"
	"testing"
	"time"
)

// A blocked Poll keeps its stream alive past the idle limit, and a
// negative wait blocks until an event arrives.
func TestPollWaitersPreventReapAndUnlimitedWait(t *testing.T) {
	start, w := pipeStarter(t)
	h := New(start, Options{Capacity: 10, Idle: 50 * time.Millisecond, ReapEvery: 20 * time.Millisecond})
	defer h.Close()
	ctx := context.Background()
	scope := Scope{All: true}
	first, err := h.Poll(ctx, scope, nil, 0, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan Result, 1)
	go func() {
		res, _ := h.Poll(ctx, scope, &first.Cursor, -1, nil, 0)
		done <- res
	}()
	// Well past Idle: the stream must still be there and not ended.
	time.Sleep(300 * time.Millisecond)
	if sts := h.Streams(); len(sts) != 1 || sts[0].Ended {
		t.Fatalf("stream reaped under a waiter: %+v", sts)
	}
	select {
	case res := <-done:
		t.Fatalf("unlimited wait returned without an event: %+v", res)
	default:
	}
	io.WriteString(w, `{"type":"session_created"}`+"\n")
	select {
	case res := <-done:
		if len(res.Events) != 1 || res.StreamError != "" {
			t.Fatalf("got %+v", res)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("unlimited wait did not wake on an event")
	}
	// Cancellation ends a wait at once.
	cctx, cancel := context.WithCancel(ctx)
	go func() { time.Sleep(50 * time.Millisecond); cancel() }()
	if _, err := h.Poll(cctx, scope, nil, -1, nil, 0); err == nil {
		t.Fatal("expected a context error")
	}
	// With no waiter the stream is reaped.
	time.Sleep(300 * time.Millisecond)
	if sts := h.Streams(); len(sts) != 0 {
		t.Fatalf("idle stream not reaped: %+v", sts)
	}
}
