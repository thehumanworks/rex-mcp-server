// Package events keeps Rex event streams running in the background and lets
// callers read them with cursors, so no event is lost between tool calls.
//
// One stream runs per scope (one session, or the whole server). A stream is
// started on first use and stopped after it has been idle for a while, unless
// it is pinned by a resource subscription. Events are kept in a bounded
// buffer with increasing sequence numbers. A reader passes the cursor it got
// last time and receives everything since, or a gap marker when the buffer
// has already dropped some of it.
//
// This shape maps directly onto the draft MCP Events specification
// (events/subscribe with cursor replay), so an adapter can be added later
// without changing how events are collected.
package events

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"time"
)

// Scope selects which events a stream follows.
type Scope struct {
	// Server is the rex --server label or address. Empty means the default.
	Server string
	// Session scopes the stream to one session. Empty with All false follows
	// server-level session lifecycle events only.
	Session string
	// All follows every server event including clients joining and leaving.
	All bool
}

// Key identifies the stream for a scope.
func (s Scope) Key() string {
	switch {
	case s.Session != "":
		return s.Server + "|session|" + s.Session
	case s.All:
		return s.Server + "|all"
	default:
		return s.Server + "|server"
	}
}

// Event is one line of rex events --json with bookkeeping.
type Event struct {
	Seq  uint64          `json:"seq"`
	At   time.Time       `json:"at"`
	Type string          `json:"type"`
	Raw  json.RawMessage `json:"event"`
}

// Starter launches the underlying stream for a scope. The returned reader
// yields newline-delimited JSON. wait blocks until the process ends and
// returns its error. close stops it.
type Starter func(ctx context.Context, scope Scope) (out io.ReadCloser, wait func() error, close func(), err error)

// Hub manages streams.
type Hub struct {
	start     Starter
	capacity  int
	idle      time.Duration
	reapEvery time.Duration
	logger    *slog.Logger

	// OnEvent, when set, is called for every event on every stream. It runs on
	// the stream's reader goroutine and must not block.
	OnEvent func(scope Scope, ev Event)

	mu      sync.Mutex
	streams map[string]*stream
	closed  bool
}

// Options configure a Hub.
type Options struct {
	// Capacity is the number of events kept per stream. Zero means 2000.
	Capacity int
	// Idle is how long an unpinned stream stays alive after its last read.
	// Zero means 15 minutes.
	Idle time.Duration
	// ReapEvery is how often idle streams are checked. Zero means a minute.
	ReapEvery time.Duration
	Logger    *slog.Logger
}

// New returns a Hub that starts streams with start.
func New(start Starter, opts Options) *Hub {
	if opts.Capacity <= 0 {
		opts.Capacity = 2000
	}
	if opts.Idle <= 0 {
		opts.Idle = 15 * time.Minute
	}
	if opts.ReapEvery <= 0 {
		opts.ReapEvery = time.Minute
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	h := &Hub{start: start, capacity: opts.Capacity, idle: opts.Idle, reapEvery: opts.ReapEvery, logger: opts.Logger, streams: map[string]*stream{}}
	go h.reap()
	return h
}

type stream struct {
	scope   Scope
	hub     *Hub
	mu      sync.Mutex
	events  []Event // ascending seq; events[0].Seq == oldest kept
	head    uint64  // next sequence number to assign
	changed chan struct{}
	err     error // set when the stream ended
	ended   bool
	pins    int
	waiters int // Poll calls currently blocked on this stream
	lastUse time.Time
	started time.Time
	cancel  func()
}

// Result is what Poll returns.
type Result struct {
	// Events since the cursor that matched the filter, oldest first.
	Events []Event `json:"events"`
	// Cursor to pass next time.
	Cursor uint64 `json:"cursor"`
	// Gap is true when the buffer dropped events between the cursor passed in
	// and the first event returned.
	Gap bool `json:"gap,omitempty"`
	// Truncated is true when more matching events were available than max.
	Truncated bool `json:"truncated,omitempty"`
	// Started is true when this call started the stream.
	Started bool `json:"started,omitempty"`
	// StreamError is set when the underlying stream has ended.
	StreamError string `json:"stream_error,omitempty"`
	// Buffered is the number of events currently held for the scope.
	Buffered int `json:"buffered"`
}

// Ensure starts the stream for scope if needed.
func (h *Hub) Ensure(ctx context.Context, scope Scope) (started bool, err error) {
	_, started, err = h.get(ctx, scope)
	return started, err
}

// Pin keeps a scope's stream alive regardless of idle time. Call the returned
// function to unpin.
func (h *Hub) Pin(ctx context.Context, scope Scope) (unpin func(), err error) {
	s, _, err := h.get(ctx, scope)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.pins++
	s.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			s.pins--
			s.lastUse = time.Now()
			s.mu.Unlock()
		})
	}, nil
}

// Poll returns matching events with seq >= since. If since is nil, the poll
// starts at the current head, so only events arriving during wait are
// returned. If wait is positive and nothing matches yet, Poll blocks until a
// matching event arrives, wait elapses, the stream ends, or ctx ends; a
// negative wait blocks with no time limit. max bounds the number of events
// returned; zero means 100.
func (h *Hub) Poll(ctx context.Context, scope Scope, since *uint64, wait time.Duration, match func(Event) bool, max int) (Result, error) {
	if max <= 0 {
		max = 100
	}
	s, started, err := h.get(ctx, scope)
	if err != nil {
		return Result{}, err
	}
	var deadline <-chan time.Time
	if wait > 0 {
		t := time.NewTimer(wait)
		defer t.Stop()
		deadline = t.C
	}
	s.mu.Lock()
	cursor := s.head
	if since != nil {
		cursor = *since
	}
	s.lastUse = time.Now()
	// A blocked Poll keeps the stream alive however long it waits; idle
	// reaping only counts time since the last Poll returned.
	s.waiters++
	defer func() {
		s.mu.Lock()
		s.waiters--
		s.lastUse = time.Now()
		s.mu.Unlock()
	}()
	for {
		res := s.collectLocked(cursor, match, max)
		res.Started = started
		if len(res.Events) > 0 || s.ended || wait == 0 {
			if s.ended && s.err != nil {
				res.StreamError = s.err.Error()
			}
			s.mu.Unlock()
			return res, nil
		}
		// Nothing yet: wait for a change.
		ch := s.changed
		// Everything up to head has been examined; resume from there.
		cursor = s.head
		s.mu.Unlock()
		select {
		case <-ch:
		case <-deadline:
			s.mu.Lock()
			res := s.collectLocked(cursor, match, max)
			res.Started = started
			s.mu.Unlock()
			return res, nil
		case <-ctx.Done():
			return Result{}, ctx.Err()
		}
		s.mu.Lock()
	}
}

// collectLocked gathers matching events from cursor. s.mu must be held.
func (s *stream) collectLocked(cursor uint64, match func(Event) bool, max int) Result {
	res := Result{Cursor: s.head, Buffered: len(s.events)}
	if len(s.events) == 0 {
		return res
	}
	oldest := s.events[0].Seq
	if cursor < oldest {
		res.Gap = true
		cursor = oldest
	}
	start := int(cursor - oldest)
	if start > len(s.events) {
		start = len(s.events)
	}
	for _, ev := range s.events[start:] {
		if match != nil && !match(ev) {
			continue
		}
		if len(res.Events) == max {
			res.Truncated = true
			res.Cursor = ev.Seq
			return res
		}
		res.Events = append(res.Events, ev)
	}
	return res
}

// Stop ends the stream for scope, if any.
func (h *Hub) Stop(scope Scope) bool {
	h.mu.Lock()
	s, ok := h.streams[scope.Key()]
	if ok {
		delete(h.streams, scope.Key())
	}
	h.mu.Unlock()
	if ok {
		s.cancel()
	}
	return ok
}

// Close stops every stream.
func (h *Hub) Close() {
	h.mu.Lock()
	h.closed = true
	streams := h.streams
	h.streams = map[string]*stream{}
	h.mu.Unlock()
	for _, s := range streams {
		s.cancel()
	}
}

// Status describes one running stream.
type Status struct {
	Scope    Scope     `json:"scope"`
	Head     uint64    `json:"cursor"`
	Buffered int       `json:"buffered"`
	Started  time.Time `json:"started"`
	LastUse  time.Time `json:"last_use"`
	Pinned   bool      `json:"pinned"`
	Ended    bool      `json:"ended"`
	Error    string    `json:"error,omitempty"`
}

// Streams lists running streams.
func (h *Hub) Streams() []Status {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []Status
	for _, s := range h.streams {
		s.mu.Lock()
		st := Status{Scope: s.scope, Head: s.head, Buffered: len(s.events), Started: s.started, LastUse: s.lastUse, Pinned: s.pins > 0, Ended: s.ended}
		if s.err != nil {
			st.Error = s.err.Error()
		}
		s.mu.Unlock()
		out = append(out, st)
	}
	return out
}

func (h *Hub) get(ctx context.Context, scope Scope) (*stream, bool, error) {
	key := scope.Key()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, false, errors.New("event hub is closed")
	}
	if s, ok := h.streams[key]; ok {
		s.mu.Lock()
		ended := s.ended
		s.mu.Unlock()
		if !ended {
			return s, false, nil
		}
		// Restart an ended stream transparently, keeping its buffer.
		delete(h.streams, key)
		s2, err := h.launch(scope, s)
		if err != nil {
			return nil, false, err
		}
		h.streams[key] = s2
		return s2, true, nil
	}
	s, err := h.launch(scope, nil)
	if err != nil {
		return nil, false, err
	}
	h.streams[key] = s
	return s, true, nil
}

// launch starts a stream. prev, when set, donates its buffer and head so
// cursors stay valid across a restart.
func (h *Hub) launch(scope Scope, prev *stream) (*stream, error) {
	// The stream outlives the request that created it.
	ctx, cancel := context.WithCancel(context.Background())
	out, wait, closeFn, err := h.start(ctx, scope)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("start event stream: %w", err)
	}
	now := time.Now()
	s := &stream{scope: scope, hub: h, changed: make(chan struct{}), lastUse: now, started: now}
	s.cancel = func() {
		closeFn()
		cancel()
	}
	if prev != nil {
		prev.mu.Lock()
		s.events = prev.events
		s.head = prev.head
		s.pins = prev.pins
		prev.mu.Unlock()
	}
	go s.read(out, wait)
	return s, nil
}

func (s *stream) read(out io.ReadCloser, wait func() error) {
	defer out.Close()
	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var probe struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal(line, &probe)
		raw := make(json.RawMessage, len(line))
		copy(raw, line)
		s.mu.Lock()
		ev := Event{Seq: s.head, At: time.Now(), Type: probe.Type, Raw: raw}
		s.head++
		s.events = append(s.events, ev)
		if len(s.events) > s.hub.capacity {
			// Drop the oldest tenth so trimming is amortized.
			drop := s.hub.capacity / 10
			if drop < 1 {
				drop = 1
			}
			s.events = append([]Event(nil), s.events[drop:]...)
		}
		close(s.changed)
		s.changed = make(chan struct{})
		s.mu.Unlock()
		if s.hub.OnEvent != nil {
			s.hub.OnEvent(s.scope, ev)
		}
	}
	err := sc.Err()
	if werr := wait(); werr != nil && err == nil {
		err = werr
	}
	s.mu.Lock()
	s.ended = true
	s.err = err
	close(s.changed)
	s.changed = make(chan struct{})
	s.mu.Unlock()
	s.hub.logger.Debug("event stream ended", "scope", s.scope.Key(), "err", err)
}

func (h *Hub) reap() {
	t := time.NewTicker(h.reapEvery)
	defer t.Stop()
	for range t.C {
		h.mu.Lock()
		if h.closed {
			h.mu.Unlock()
			return
		}
		now := time.Now()
		for key, s := range h.streams {
			s.mu.Lock()
			idle := s.pins == 0 && s.waiters == 0 && now.Sub(s.lastUse) > h.idle
			s.mu.Unlock()
			if idle {
				delete(h.streams, key)
				s.cancel()
				h.logger.Debug("event stream reaped", "scope", key)
			}
		}
		h.mu.Unlock()
	}
}

// Summary is what Flatten extracts from an event for filtering.
type Summary struct {
	// Types is the chain of type names from the outside in, for example
	// ["session_event", "block_event", "child_exited"].
	Types     []string
	SessionID string
	WindowID  string
	BlockID   string
	Name      string
}

// Flatten walks the nested type/payload envelopes that rex events emit.
func Flatten(raw json.RawMessage) Summary {
	var sum Summary
	var node map[string]json.RawMessage
	cur := raw
	for depth := 0; depth < 6 && len(cur) > 0; depth++ {
		node = nil
		if json.Unmarshal(cur, &node) != nil || node == nil {
			break
		}
		if t, ok := str(node["type"]); ok {
			sum.Types = append(sum.Types, t)
		}
		if n, ok := str(node["name"]); ok {
			sum.Name = n
			sum.Types = append(sum.Types, n)
		}
		if v, ok := str(node["session_id"]); ok && sum.SessionID == "" {
			sum.SessionID = v
		}
		if v, ok := str(node["window_id"]); ok && sum.WindowID == "" {
			sum.WindowID = v
		}
		if v, ok := str(node["block_id"]); ok && sum.BlockID == "" {
			sum.BlockID = v
		}
		payload, ok := node["payload"]
		if !ok {
			break
		}
		var pl map[string]json.RawMessage
		if json.Unmarshal(payload, &pl) != nil || pl == nil {
			break
		}
		for _, k := range []string{"session_id", "window_id", "block_id"} {
			if v, ok := str(pl[k]); ok {
				switch k {
				case "session_id":
					if sum.SessionID == "" {
						sum.SessionID = v
					}
				case "window_id":
					if sum.WindowID == "" {
						sum.WindowID = v
					}
				case "block_id":
					if sum.BlockID == "" {
						sum.BlockID = v
					}
				}
			}
		}
		if inner, ok := pl["event"]; ok {
			cur = inner
			continue
		}
		if _, hasName := pl["name"]; hasName {
			cur = payload
			continue
		}
		break
	}
	return sum
}

func str(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}
