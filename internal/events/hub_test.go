package events

import (
	"context"
	"encoding/json"
	"io"
	"testing"
	"time"
)

// pipeStarter feeds lines written to w into the hub.
func pipeStarter(t *testing.T) (Starter, *io.PipeWriter) {
	r, w := io.Pipe()
	start := func(ctx context.Context, scope Scope) (io.ReadCloser, func() error, func(), error) {
		return r, func() error { return nil }, func() { w.Close() }, nil
	}
	return start, w
}

func TestPollCursorAndWait(t *testing.T) {
	start, w := pipeStarter(t)
	h := New(start, Options{Capacity: 10})
	defer h.Close()
	ctx := context.Background()
	scope := Scope{All: true}

	res, err := h.Poll(ctx, scope, nil, 0, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Started || res.Cursor != 0 || len(res.Events) != 0 {
		t.Fatalf("first poll: %+v", res)
	}

	go func() {
		time.Sleep(50 * time.Millisecond)
		io.WriteString(w, `{"type":"session_created","payload":{"session_id":"session:1"}}`+"\n")
	}()
	res, err = h.Poll(ctx, scope, &res.Cursor, 2*time.Second, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Events) != 1 || res.Events[0].Type != "session_created" || res.Cursor != 1 {
		t.Fatalf("second poll: %+v", res)
	}

	// Nothing new: a bounded wait returns empty.
	begin := time.Now()
	res2, _ := h.Poll(ctx, scope, &res.Cursor, 100*time.Millisecond, nil, 0)
	if len(res2.Events) != 0 || time.Since(begin) < 90*time.Millisecond {
		t.Fatalf("expected an empty result after the wait: %+v", res2)
	}

	// Overflow produces a gap for a stale cursor.
	for i := 0; i < 25; i++ {
		io.WriteString(w, `{"type":"x"}`+"\n")
	}
	time.Sleep(50 * time.Millisecond)
	zero := uint64(0)
	res3, _ := h.Poll(ctx, scope, &zero, 0, nil, 1000)
	if !res3.Gap || res3.Buffered > 10 {
		t.Fatalf("expected gap with bounded buffer: %+v", res3)
	}

	// Filter and max.
	match := func(ev Event) bool { return ev.Type == "x" }
	res4, _ := h.Poll(ctx, scope, &zero, 0, match, 3)
	if len(res4.Events) != 3 || !res4.Truncated || res4.Cursor != res4.Events[2].Seq+1 {
		t.Fatalf("expected truncated page of 3: %+v", res4)
	}

	// End of stream is reported.
	w.Close()
	time.Sleep(50 * time.Millisecond)
	if sts := h.Streams(); len(sts) != 1 || !sts[0].Ended {
		t.Fatalf("expected ended stream: %+v", sts)
	}
}

func TestFlatten(t *testing.T) {
	raw := json.RawMessage(`{"type":"session_event","payload":{"session_id":"session:1","event":{"type":"block_event","payload":{"block_id":"block:2","creator_name":"com.superlogical.terminal","name":"child_exited","payload":{"exit_code":3}}}}}`)
	sum := Flatten(raw)
	if sum.SessionID != "session:1" || sum.BlockID != "block:2" || sum.Name != "child_exited" {
		t.Fatalf("%+v", sum)
	}
	want := []string{"session_event", "block_event", "child_exited"}
	if len(sum.Types) != len(want) {
		t.Fatalf("types %v", sum.Types)
	}
	for i := range want {
		if sum.Types[i] != want[i] {
			t.Fatalf("types %v", sum.Types)
		}
	}
	// Session-scoped shape (no outer envelope).
	raw2 := json.RawMessage(`{"type":"session_view_changed","payload":{"revision":5}}`)
	if s := Flatten(raw2); len(s.Types) != 1 || s.Types[0] != "session_view_changed" {
		t.Fatalf("%+v", s)
	}
}
