package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/thehumanworks/rex-mcp-server/internal/events"
	"github.com/thehumanworks/rex-mcp-server/internal/rexcli"
)

// rex_wait waits for one of two conditions on a target:
//
//   - until=exit (the default, unchanged from earlier versions): the
//     terminal's program exits, or a non-terminal pane, window, or session
//     closes. This is rex wait, which also answers at once for a program
//     that already exited.
//   - until=status: the program in a terminal pane reports a status through
//     OSC 7501 (the Program Status Protocol) that is in a chosen set of
//     states, by default every state other than working: idle, done,
//     blocked, error. Coding agents such as Claude Code report working
//     while they run a turn and settle when the turn ends or they need the
//     user, so this is how to wait for an interactive agent whose process
//     stays alive. Process exit, the record being removed, and the pane
//     closing also end the wait, with their own outcome.
//
// Every wait has two independent limits. timeout is the condition's
// deadline, owned by this server; it may be "none". The MCP client's
// request deadline is outside this server's control, so a wait longer than
// it uses return_after: the server keeps the wait running as a watch and
// the call returns pending with a watch id, which later calls resume. The
// watch holds the subscription and the result, so nothing is lost between
// calls.

const (
	waitUntilExit   = "exit"
	waitUntilStatus = "status"

	// watchLimit bounds watches per server; finished ones are evicted first.
	watchLimit = 32
	// watchResultTTL is how long a finished watch keeps its result.
	watchResultTTL = 10 * time.Minute
	// watchIdle cancels a running watch nobody has resumed for this long.
	watchIdle = 15 * time.Minute
	// resumeDefault is return_after when a resume call gives none.
	resumeDefault = 30 * time.Second
	// streamSettle is how long a status wait gives a freshly started event
	// stream to deliver its first event before reading the current state.
	streamSettle = 2 * time.Second
)

// statusStates are the OSC 7501 states, in the order the protocol lists them.
var statusStates = []string{"idle", "working", "done", "blocked", "error"}

// settledStates is the default set for until=status: every state but working.
var settledStates = []string{"idle", "done", "blocked", "error"}

type waitIn struct {
	Target      string   `json:"target,omitempty" jsonschema:"Block, window, or session to wait for: ID, label, ID suffix, or a window's one-based position. Defaults to the caller's pane. until=status needs a terminal pane."`
	Until       string   `json:"until,omitempty" jsonschema:"exit (default): the pane's program exits or the pane, window, or session closes. status: the pane's program reports a status in states through OSC 7501, for example an agent finishing its turn (idle or done), needing the user (blocked), or failing (error); process exit, record removal, and pane close end it too."`
	Timeout     string   `json:"timeout,omitempty" jsonschema:"Deadline for the condition (e.g. 30s, 10m). Default 60s. none waits until the condition is met, the client cancels, or the server disconnects. Longer than the client's request deadline? Add return_after."`
	ReturnAfter string   `json:"return_after,omitempty" jsonschema:"Return after this long (e.g. 45s) even if the condition is not met: the wait keeps running on the server as a watch and the result says pending with a watch id. Use it when timeout is longer than the client's request deadline. Also the maximum blocking time of a resume (default 30s)."`
	Watch       string   `json:"watch,omitempty" jsonschema:"Resume this watch id from an earlier pending result instead of starting a new wait. Other targeting arguments are ignored."`
	States      []string `json:"states,omitempty" jsonschema:"For until=status: the states that end the wait. Default idle, done, blocked, error (anything but working). Message updates that keep the same state never end it."`
	Record      string   `json:"record,omitempty" jsonschema:"For until=status: the status record id to watch. Default: the root record (the program's own). * means any record."`
	Cursor      *uint64  `json:"cursor,omitempty" jsonschema:"For until=status: a rex_events cursor taken before the input was sent. Only status changes after it count and the current state is not consulted, so a state left over from the previous turn cannot end the wait early."`
	Cancel      bool     `json:"cancel,omitempty" jsonschema:"With watch: cancel the watch instead of resuming it"`
	List        bool     `json:"list,omitempty" jsonschema:"Report the server's watches instead of waiting"`
	Session     string   `json:"session,omitempty" jsonschema:"Session ID or label. Defaults to the caller's session."`
	Window      string   `json:"window,omitempty" jsonschema:"Window (tab) to scope the lookup to"`
	Server      string   `json:"server,omitempty" jsonschema:"Rex host label or address instead of the default server"`
}

// statusRecord is one OSC 7501 record as rex reports it.
type statusRecord struct {
	ID           string `json:"id,omitempty"`
	State        string `json:"state"`
	Kind         string `json:"kind,omitempty"`
	Progress     *int   `json:"progress,omitempty"`
	App          string `json:"app,omitempty"`
	EffectiveApp string `json:"effective_app,omitempty"`
	Title        string `json:"title,omitempty"`
	Msg          string `json:"msg,omitempty"`
	UpdatedAt    string `json:"updated_at,omitempty"`
	Owner        *struct {
		PID  int    `json:"pid"`
		Name string `json:"name"`
	} `json:"owner,omitempty"`
}

type waitOut struct {
	Server   string `json:"server,omitempty"`
	Target   string `json:"target"`
	Until    string `json:"until,omitempty"`
	Block    string `json:"block,omitempty"`
	Session  string `json:"session,omitempty"`
	Ended    bool   `json:"ended"`
	Outcome  string `json:"outcome,omitempty"`
	TimedOut bool   `json:"timed_out,omitempty"`
	ExitCode *int   `json:"exit_code,omitempty"`
	Error    string `json:"error,omitempty"`
	// Payload is what rex wait printed (until=exit).
	Payload json.RawMessage `json:"payload,omitempty"`
	// Status fields (until=status).
	State    string        `json:"state,omitempty"`
	RecordID string        `json:"record_id,omitempty"`
	Record   *statusRecord `json:"record,omitempty"`
	Reason   string        `json:"reason,omitempty"`
	Already  bool          `json:"already,omitempty"`
	Gap      bool          `json:"gap,omitempty"`
	// LastStatus is the most recent record seen that did not end the wait,
	// so a timed-out or pending result still shows what the program is doing.
	LastStatus *statusRecord `json:"last_status,omitempty"`
	ElapsedMs  int64         `json:"elapsed_ms,omitempty"`
	// Watch fields.
	Pending  bool   `json:"pending,omitempty"`
	Watch    string `json:"watch,omitempty"`
	Deadline string `json:"deadline,omitempty"`
	Hint     string `json:"hint,omitempty"`
}

// waitSpec is a wait with every argument resolved.
type waitSpec struct {
	target, session, window, server string
	until                           string
	timeout                         time.Duration // <= 0: none
	states                          map[string]bool
	record                          string // "" root, "*" any
	cursor                          *uint64
}

func (s *Server) registerWait() {
	schema := schemaFor[waitIn](func(sc *jsonschema.Schema) {
		enum(sc, "until", waitUntilExit, waitUntilStatus)
		dflt(sc, "until", waitUntilExit)
		sc.Properties["states"].Items = &jsonschema.Schema{Type: "string", Enum: anySlice(statusStates)}
	})
	addTool(s, &mcp.Tool{
		Name:        "rex_wait",
		Title:       "Wait for a program to exit or report a status",
		Description: "Block until a terminal pane's program exits (returning its exit code), a pane, window, or session closes, or, with until=status, until the program reports a status through the Program Status Protocol: an agent's turn ending (idle, done), it needing the user (blocked), or failing (error). timeout is the condition's deadline (none allowed). When it is longer than the client's own request deadline, pass return_after: the server keeps waiting as a watch and the call returns pending with a watch id to resume. A timeout says nothing about success; capture the pane to see its state.",
		Annotations: readOnly,
		InputSchema: schema,
	}, func(ctx context.Context, req *mcp.CallToolRequest, in waitIn) (*mcp.CallToolResult, any, error) {
		if in.List {
			return jsonResult(map[string]any{"watches": s.listWatches()}), nil, nil
		}
		if in.Watch != "" {
			return s.resumeWatch(ctx, req, in)
		}
		spec, err := s.waitSpec(in)
		if err != nil {
			return nil, nil, err
		}
		if in.ReturnAfter != "" {
			after, unlimited, err := parseWait(in.ReturnAfter, 0)
			if err != nil {
				return nil, nil, err
			}
			if unlimited || after <= 0 {
				return nil, nil, fmt.Errorf("return_after must be a finite duration such as 45s")
			}
			w, err := s.startWatch(spec)
			if err != nil {
				return nil, nil, err
			}
			return jsonResult(s.awaitWatch(ctx, req, w, after)), nil, nil
		}
		stop := s.progress(ctx, req, func() string { return "waiting for " + spec.target + " until " + spec.until })
		defer stop()
		return jsonResult(s.runWait(ctx, spec, nil)), nil, nil
	})
}

func anySlice(v []string) []any {
	out := make([]any, len(v))
	for i, s := range v {
		out[i] = s
	}
	return out
}

// waitSpec validates the arguments of a new wait.
func (s *Server) waitSpec(in waitIn) (waitSpec, error) {
	tg := s.target(in.Server)
	spec := waitSpec{target: tg.blockOr(in.Target), window: in.Window, server: tg.server, until: in.Until, record: in.Record, cursor: in.Cursor}
	if spec.target == "" {
		if tg.remote {
			return spec, fmt.Errorf("target is required when server is set: the caller's pane belongs to the local server, not to %s", tg.label())
		}
		return spec, fmt.Errorf("target is required when the server has no default pane")
	}
	var err error
	spec.session, err = tg.sessionArg(in.Session)
	if err != nil {
		return spec, err
	}
	if spec.until == "" {
		spec.until = waitUntilExit
	}
	d, unlimited, err := parseWait(in.Timeout, 60*time.Second)
	if err != nil {
		return spec, err
	}
	if !unlimited && d <= 0 {
		return spec, fmt.Errorf("timeout must be positive or none")
	}
	if !unlimited {
		spec.timeout = d
	}
	switch spec.until {
	case waitUntilExit:
		if len(in.States) > 0 || in.Record != "" || in.Cursor != nil {
			return spec, fmt.Errorf("states, record, and cursor apply to until=status")
		}
	case waitUntilStatus:
		states := in.States
		if len(states) == 0 {
			states = settledStates
		}
		spec.states = map[string]bool{}
		for _, st := range states {
			known := false
			for _, k := range statusStates {
				known = known || k == st
			}
			if !known {
				return spec, fmt.Errorf("unknown state %q: states are %s", st, strings.Join(statusStates, ", "))
			}
			spec.states[st] = true
		}
	default:
		return spec, fmt.Errorf("until must be %s or %s", waitUntilExit, waitUntilStatus)
	}
	return spec, nil
}

// parseWait reads a duration that may also be "none" for no limit.
func parseWait(v string, def time.Duration) (d time.Duration, unlimited bool, err error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "none", "unlimited", "forever", "infinite":
		return 0, true, nil
	}
	d, err = parseDuration(v, def)
	return d, false, err
}

// runWait performs a wait to completion, timeout, or ctx cancellation.
// onStatus, when set, receives every status record seen along the way.
func (s *Server) runWait(ctx context.Context, spec waitSpec, onStatus func(statusRecord)) waitOut {
	start := time.Now()
	var out waitOut
	tg := s.target(spec.server)
	cli := tg.cli
	switch spec.until {
	case waitUntilStatus:
		out = s.statusWait(ctx, cli, spec, onStatus)
	default:
		out = s.waitFor(ctx, cli, spec.session, spec.window, spec.target, spec.timeout)
		out.Until = waitUntilExit
		switch {
		case out.TimedOut:
			out.Outcome = "timeout"
		case out.Ended:
			out.Outcome = "exited"
		default:
			out.Outcome = "error"
		}
	}
	if ctx.Err() != nil && !out.Ended && !out.TimedOut {
		out.Outcome = "cancelled"
		if out.Error == "" {
			out.Error = "wait cancelled: " + ctx.Err().Error()
		}
	}
	if tg.remote {
		out.Server = tg.server
	}
	out.ElapsedMs = time.Since(start).Milliseconds()
	return out
}

// waitFor runs rex wait and interprets its exit status. d <= 0 means no
// deadline: rex wait runs until the target ends, ctx is cancelled, or the
// server disconnects.
func (s *Server) waitFor(ctx context.Context, cli *rexcli.Client, session, window, target string, d time.Duration) waitOut {
	out := waitOut{Target: target}
	c := *cli
	args := []string{"wait"}
	args = append(args, flag("-s", session)...)
	args = append(args, flag("-w", window)...)
	args = append(args, target)
	if d > 0 {
		c.ExecTimeout = d + 15*time.Second
		args = append(args, "--for", d.String())
	} else {
		c.ExecTimeout = -1
	}
	args = append(args, "--json")
	raw, err := c.Run(ctx, args...)
	if len(strings.TrimSpace(string(raw))) > 0 && json.Valid(raw) {
		out.Payload = json.RawMessage(strings.TrimSpace(string(raw)))
		var p struct {
			ExitCode *int   `json:"exit_code"`
			Error    string `json:"error"`
		}
		if json.Unmarshal(raw, &p) == nil {
			out.ExitCode = p.ExitCode
		}
	}
	if err == nil {
		out.Ended = true
		if out.ExitCode == nil && out.Payload == nil {
			out.ExitCode = ptr(0)
		}
		return out
	}
	var re *rexcli.Error
	if errors.As(err, &re) {
		if ctx.Err() != nil {
			out.Error = re.Message
			return out
		}
		if re.IsTimeout() || errors.Is(re, context.DeadlineExceeded) {
			out.TimedOut = true
			return out
		}
		out.Ended = true
		if out.ExitCode == nil {
			out.ExitCode = ptr(re.ExitCode)
		}
		if out.Payload == nil {
			out.Error = re.Message
		}
		return out
	}
	out.Error = err.Error()
	return out
}

// ---------------------------------------------------------------- status

// statusWait waits for a program status event. The order matters: the
// event stream is running before the current state is read, so a change
// between the read and the first poll is still in the buffer.
func (s *Server) statusWait(ctx context.Context, cli *rexcli.Client, spec waitSpec, onStatus func(statusRecord)) waitOut {
	out := waitOut{Target: spec.target, Until: waitUntilStatus}
	fail := func(err error) waitOut {
		out.Outcome = "error"
		out.Error = s.target(spec.server).toolErr(ctx, err).Error()
		return out
	}
	var deadline time.Time
	if spec.timeout > 0 {
		deadline = time.Now().Add(spec.timeout)
	}

	// Resolve the target to a full block ID; events carry full IDs.
	var bi struct {
		SessionID string `json:"session_id"`
		Block     struct {
			BlockID string `json:"block_id"`
			Creator string `json:"creator_name"`
		} `json:"block"`
	}
	args := append([]string{"block", "inspect"}, flag("-s", spec.session)...)
	args = append(args, flag("-w", spec.window)...)
	args = append(args, spec.target, "--json")
	if err := cli.RunJSON(ctx, &bi, args...); err != nil {
		return fail(err)
	}
	if bi.Block.BlockID == "" {
		return fail(fmt.Errorf("could not resolve %q to a pane", spec.target))
	}
	block, session := bi.Block.BlockID, bi.SessionID
	if session == "" {
		session = spec.session
	}
	out.Block, out.Session = block, session
	scope := events.Scope{Server: spec.server, Session: session}

	// Subscribe before looking, so nothing between the look and the first
	// poll is missed.
	first, err := s.hub.Poll(ctx, scope, nil, 0, nil, 1)
	if err != nil {
		return fail(err)
	}
	cursor := first.Cursor
	if first.Started {
		// A new rex events process takes a moment to subscribe; its own
		// client_connected event shows it is live.
		_, _ = s.hub.Poll(ctx, scope, &cursor, streamSettle, nil, 1)
	}
	if spec.cursor != nil {
		cursor = *spec.cursor
	}

	var last *statusRecord
	note := func(r statusRecord) {
		rc := r
		last = &rc
		if onStatus != nil {
			onStatus(r)
		}
	}
	current := func() (waitOut, bool) {
		res, ok, err := s.currentStatus(ctx, cli, session, block, spec, note)
		if err != nil {
			return fail(err), true
		}
		if ok {
			res.Target, res.Until, res.Block, res.Session = spec.target, waitUntilStatus, block, session
			res.Already = true
			return res, true
		}
		return waitOut{}, false
	}
	if spec.cursor == nil {
		if res, done := current(); done {
			return res
		}
	}

	match := func(ev events.Event) bool {
		sum := events.Flatten(ev.Raw)
		if sum.BlockID != block {
			return false
		}
		for _, t := range sum.Types {
			switch t {
			case "block_closed", "child_exited", "program_status_changed", "program_status_removed":
				return true
			}
		}
		return false
	}
	failures := 0
	for {
		wait := time.Hour
		if !deadline.IsZero() {
			wait = time.Until(deadline)
			if wait <= 0 {
				out.Outcome, out.TimedOut, out.LastStatus = "timeout", true, last
				return out
			}
		}
		res, err := s.hub.Poll(ctx, scope, &cursor, wait, match, 20)
		if err != nil {
			return fail(err)
		}
		if res.Gap {
			out.Gap = true
		}
		if res.Started || res.Gap {
			// Events were lost (stream restarted, or the buffer wrapped):
			// the current state is the only truth.
			if r, done := current(); done {
				r.Gap = out.Gap
				return r
			}
		}
		for _, ev := range res.Events {
			cursor = ev.Seq + 1
			if o, done := statusEvent(ev, spec, note); done {
				o.Target, o.Until, o.Block, o.Session, o.Gap = spec.target, waitUntilStatus, block, session, out.Gap
				o.Ended = true
				return o
			}
		}
		if len(res.Events) == 0 {
			cursor = res.Cursor
		}
		if res.StreamError != "" && len(res.Events) == 0 {
			failures++
			if failures >= 3 {
				return fail(fmt.Errorf("event stream keeps ending: %s", res.StreamError))
			}
			select {
			case <-time.After(time.Second):
			case <-ctx.Done():
				return fail(ctx.Err())
			}
			continue
		}
		failures = 0
	}
}

// currentStatus reads the pane's status records and process. It reports
// ok when the wait is already satisfied: a record in a wanted state, or a
// program that has already exited.
func (s *Server) currentStatus(ctx context.Context, cli *rexcli.Client, session, block string, spec waitSpec, note func(statusRecord)) (waitOut, bool, error) {
	scope := append([]string{"block", "call"}, flag("-s", session)...)
	scope = append(scope, "-b", block)
	var ps struct {
		Records []statusRecord `json:"records"`
	}
	if err := cli.RunJSON(ctx, &ps, append(scope, "program_status")...); err != nil {
		return waitOut{}, false, err
	}
	// Newest first, so "any record" picks the latest matching one.
	sort.SliceStable(ps.Records, func(i, j int) bool { return ps.Records[i].UpdatedAt > ps.Records[j].UpdatedAt })
	for _, r := range ps.Records {
		if !recordSelected(spec.record, r.ID) {
			continue
		}
		note(r)
		if spec.states[r.State] {
			rc := r
			return waitOut{Ended: true, Outcome: "status", State: r.State, RecordID: r.ID, Record: &rc}, true, nil
		}
	}
	var pr struct {
		Child    json.RawMessage `json:"child"`
		LastExit json.RawMessage `json:"last_exit"`
	}
	if err := cli.RunJSON(ctx, &pr, append(scope, "process")...); err != nil {
		return waitOut{}, false, err
	}
	if len(pr.Child) == 0 || string(pr.Child) == "null" {
		out := waitOut{Ended: true, Outcome: "exited"}
		out.ExitCode = exitCodeOf(pr.LastExit)
		return out, true, nil
	}
	return waitOut{}, false, nil
}

// exitCodeOf reads an exit code from rex's last_exit or child_exited
// payloads, which are objects with exit_code, or a bare number.
func exitCodeOf(raw json.RawMessage) *int {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var obj struct {
		ExitCode *int `json:"exit_code"`
	}
	if json.Unmarshal(raw, &obj) == nil && obj.ExitCode != nil {
		return obj.ExitCode
	}
	var n int
	if json.Unmarshal(raw, &n) == nil {
		return &n
	}
	return nil
}

func recordSelected(want, id string) bool {
	return want == "*" || want == id
}

// statusEvent interprets one event about the pane. It reports done when
// the event ends the wait.
func statusEvent(ev events.Event, spec waitSpec, note func(statusRecord)) (waitOut, bool) {
	name, payload := innermost(ev.Raw)
	switch name {
	case "block_closed":
		return waitOut{Outcome: "closed"}, true
	case "child_exited":
		out := waitOut{Outcome: "exited", ExitCode: exitCodeOf(payload)}
		var p struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(payload, &p) == nil && p.Error != "" && out.ExitCode != nil && *out.ExitCode != 0 {
			out.Reason = p.Error
		}
		return out, true
	case "program_status_changed":
		var p struct {
			ID     string       `json:"id"`
			Record statusRecord `json:"record"`
			Reason string       `json:"reason"`
		}
		if json.Unmarshal(payload, &p) != nil {
			return waitOut{}, false
		}
		if p.Record.ID == "" {
			p.Record.ID = p.ID
		}
		if !recordSelected(spec.record, p.Record.ID) {
			return waitOut{}, false
		}
		note(p.Record)
		if spec.states[p.Record.State] {
			rc := p.Record
			return waitOut{Outcome: "status", State: rc.State, RecordID: rc.ID, Record: &rc, Reason: p.Reason}, true
		}
	case "program_status_removed":
		var p struct {
			IDs    []string `json:"ids"`
			Reason string   `json:"reason"`
		}
		if json.Unmarshal(payload, &p) != nil {
			return waitOut{}, false
		}
		for _, id := range p.IDs {
			if recordSelected(spec.record, id) {
				return waitOut{Outcome: "removed", RecordID: id, Reason: p.Reason}, true
			}
		}
	}
	return waitOut{}, false
}

// innermost returns the name and payload of the innermost event in the
// session_event / block_event envelopes: for a terminal event the block
// event's name and its payload, otherwise the innermost type and payload.
func innermost(raw json.RawMessage) (string, json.RawMessage) {
	cur := raw
	name := ""
	var payload json.RawMessage
	for depth := 0; depth < 6; depth++ {
		var node struct {
			Type    string          `json:"type"`
			Name    string          `json:"name"`
			Payload json.RawMessage `json:"payload"`
		}
		if json.Unmarshal(cur, &node) != nil {
			break
		}
		if node.Name != "" {
			return node.Name, node.Payload
		}
		name, payload = node.Type, node.Payload
		var pl struct {
			Event json.RawMessage `json:"event"`
			Name  string          `json:"name"`
		}
		if json.Unmarshal(node.Payload, &pl) != nil {
			break
		}
		switch {
		case len(pl.Event) > 0:
			cur = pl.Event
		case pl.Name != "":
			cur = node.Payload
		default:
			return name, payload
		}
	}
	return name, payload
}

// --------------------------------------------------------------- watches

// watch is a wait that runs on the server across requests.
type watch struct {
	id      string
	spec    waitSpec
	created time.Time
	cancel  context.CancelFunc
	done    chan struct{}

	mu       sync.Mutex
	lastPoll time.Time
	last     *statusRecord
	result   waitOut
	finished time.Time
}

// watchInfo describes a watch in list results.
type watchInfo struct {
	Watch      string        `json:"watch"`
	Target     string        `json:"target"`
	Until      string        `json:"until"`
	Server     string        `json:"server,omitempty"`
	Running    bool          `json:"running"`
	Created    string        `json:"created"`
	Deadline   string        `json:"deadline,omitempty"`
	LastStatus *statusRecord `json:"last_status,omitempty"`
	Outcome    string        `json:"outcome,omitempty"`
}

func (s *Server) startWatch(spec waitSpec) (*watch, error) {
	s.watchMu.Lock()
	defer s.watchMu.Unlock()
	s.sweepWatchesLocked(time.Now())
	if len(s.watches) >= watchLimit {
		return nil, fmt.Errorf("too many watches (%d); resume or cancel some first (rex_wait list=true)", len(s.watches))
	}
	s.watchSeq++
	ctx, cancel := context.WithCancel(context.Background())
	w := &watch{id: fmt.Sprintf("w%d", s.watchSeq), spec: spec, created: time.Now(), lastPoll: time.Now(), cancel: cancel, done: make(chan struct{})}
	if s.watches == nil {
		s.watches = map[string]*watch{}
	}
	s.watches[w.id] = w
	go func() {
		res := s.runWait(ctx, spec, func(r statusRecord) {
			w.mu.Lock()
			rc := r
			w.last = &rc
			w.mu.Unlock()
		})
		w.mu.Lock()
		w.result = res
		w.finished = time.Now()
		w.mu.Unlock()
		close(w.done)
	}()
	return w, nil
}

// awaitWatch blocks up to after for the watch to finish.
func (s *Server) awaitWatch(ctx context.Context, req *mcp.CallToolRequest, w *watch, after time.Duration) waitOut {
	w.mu.Lock()
	w.lastPoll = time.Now()
	w.mu.Unlock()
	stop := s.progress(ctx, req, func() string { return "watch " + w.id + " waiting for " + w.spec.target })
	defer stop()
	t := time.NewTimer(after)
	defer t.Stop()
	select {
	case <-w.done:
	case <-t.C:
	case <-ctx.Done():
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.lastPoll = time.Now()
	select {
	case <-w.done:
		res := w.result
		res.Watch = w.id
		return res
	default:
	}
	out := waitOut{Target: w.spec.target, Until: w.spec.until, Pending: true, Watch: w.id, LastStatus: w.last, ElapsedMs: time.Since(w.created).Milliseconds()}
	if s.target(w.spec.server).remote {
		out.Server = w.spec.server
	}
	if w.spec.timeout > 0 {
		out.Deadline = w.created.Add(w.spec.timeout).Format(time.RFC3339)
	}
	out.Hint = fmt.Sprintf("Still waiting. Call rex_wait with watch=%s (and return_after) to resume; the watch keeps running meanwhile.", w.id)
	return out
}

func (s *Server) resumeWatch(ctx context.Context, req *mcp.CallToolRequest, in waitIn) (*mcp.CallToolResult, any, error) {
	s.watchMu.Lock()
	s.sweepWatchesLocked(time.Now())
	w := s.watches[in.Watch]
	if w != nil && in.Cancel {
		delete(s.watches, in.Watch)
	}
	s.watchMu.Unlock()
	if w == nil {
		return nil, nil, fmt.Errorf("no watch %q: it finished more than %s ago, was not resumed for %s, or never existed (rex_wait list=true shows the watches)", in.Watch, watchResultTTL, watchIdle)
	}
	if in.Cancel {
		w.cancel()
		<-w.done
		w.mu.Lock()
		res := w.result
		w.mu.Unlock()
		res.Watch = w.id
		if !res.Ended && !res.TimedOut {
			res.Outcome = "cancelled"
		}
		return jsonResult(res), nil, nil
	}
	after, unlimited, err := parseWait(in.ReturnAfter, resumeDefault)
	if err != nil {
		return nil, nil, err
	}
	if unlimited {
		after = 100 * 365 * 24 * time.Hour
	}
	return jsonResult(s.awaitWatch(ctx, req, w, after)), nil, nil
}

func (s *Server) listWatches() []watchInfo {
	s.watchMu.Lock()
	defer s.watchMu.Unlock()
	s.sweepWatchesLocked(time.Now())
	out := []watchInfo{}
	for _, w := range s.watches {
		w.mu.Lock()
		info := watchInfo{Watch: w.id, Target: w.spec.target, Until: w.spec.until, Server: w.spec.server, Running: w.finished.IsZero(), Created: w.created.Format(time.RFC3339), LastStatus: w.last, Outcome: w.result.Outcome}
		if w.spec.timeout > 0 {
			info.Deadline = w.created.Add(w.spec.timeout).Format(time.RFC3339)
		}
		w.mu.Unlock()
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created < out[j].Created })
	return out
}

// sweepWatchesLocked drops finished watches past their TTL and cancels
// running ones nobody has resumed for a while. s.watchMu must be held.
func (s *Server) sweepWatchesLocked(now time.Time) {
	for id, w := range s.watches {
		w.mu.Lock()
		finished, lastPoll := w.finished, w.lastPoll
		w.mu.Unlock()
		switch {
		case !finished.IsZero() && now.Sub(finished) > watchResultTTL:
			delete(s.watches, id)
		case finished.IsZero() && now.Sub(lastPoll) > watchIdle:
			s.log.Debug("watch cancelled: not resumed", "watch", id)
			w.cancel()
			delete(s.watches, id)
		}
	}
}

// reapWatches runs the sweep periodically until stop closes.
func (s *Server) reapWatches(stop <-chan struct{}) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			s.watchMu.Lock()
			s.sweepWatchesLocked(time.Now())
			s.watchMu.Unlock()
		case <-stop:
			return
		}
	}
}

// closeWatches cancels every watch.
func (s *Server) closeWatches() {
	s.watchMu.Lock()
	ws := s.watches
	s.watches = map[string]*watch{}
	s.watchMu.Unlock()
	for _, w := range ws {
		w.cancel()
	}
}

// -------------------------------------------------------------- progress

// progress sends MCP progress notifications for a long call while it runs,
// when the client asked for them with a progress token. Clients that
// extend their request deadline on progress keep the call alive; others
// (Claude Code among them) ignore the notifications. The returned function
// stops them.
func (s *Server) progress(ctx context.Context, req *mcp.CallToolRequest, message func() string) func() {
	if req == nil || req.Session == nil || req.Params == nil || req.Params.GetProgressToken() == nil {
		return func() {}
	}
	token := req.Params.GetProgressToken()
	stop := make(chan struct{})
	var once sync.Once
	go func() {
		t := time.NewTicker(progressInterval)
		defer t.Stop()
		n := 0.0
		for {
			select {
			case <-t.C:
				n++
				nctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				_ = req.Session.NotifyProgress(nctx, &mcp.ProgressNotificationParams{ProgressToken: token, Progress: n, Message: message()})
				cancel()
			case <-stop:
				return
			case <-ctx.Done():
				return
			}
		}
	}()
	return func() { once.Do(func() { close(stop) }) }
}

// progressInterval is how often a blocked call reports progress.
var progressInterval = 10 * time.Second
