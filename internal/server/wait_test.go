package server

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/thehumanworks/rex-mcp-server/internal/rexcli"
)

// These tests run the server against a fake rex: a shell script whose
// world is a directory of files the test edits. Events are the lines of
// events.jsonl, which the fake follows; block inspect, program_status,
// process, and wait answer from files. Nothing here needs a Rex server, so
// the timing is deterministic. The live counterparts are in
// integration_test.go and wait_live_test.go.

const fakeRexScript = `#!/bin/sh
D="$FAKE_REX_DIR"
echo "$@" >> "$D/calls.log"
while [ $# -gt 0 ]; do
  case "$1" in
    --color=never) shift ;;
    --server|--timeout) shift 2 ;;
    *) break ;;
  esac
done
cmd="$1"; shift
case "$cmd" in
  events)
    exec tail -n +1 -f "$D/events.jsonl"
    ;;
  block)
    sub="$1"; shift
    case "$sub" in
      inspect)
        target=""
        while [ $# -gt 0 ]; do case "$1" in -s|-w) shift 2 ;; --json) shift ;; *) target="$1"; shift ;; esac; done
        if [ -f "$D/block-$target.json" ]; then cat "$D/block-$target.json"; else echo "Error: block target \"$target\" not found" >&2; exit 1; fi
        ;;
      call)
        method=""
        while [ $# -gt 0 ]; do case "$1" in -s|-w|-b) shift 2 ;; *) method="$1"; shift ;; esac; done
        [ -f "$D/on-$method.sh" ] && . "$D/on-$method.sh"
        if [ -f "$D/$method.json" ]; then cat "$D/$method.json"; else echo "Error: unknown method $method" >&2; exit 1; fi
        ;;
      *) echo "Error: unknown block command $sub" >&2; exit 1 ;;
    esac
    ;;
  wait)
    echo $$ > "$D/wait.pid"
    echo "$@" > "$D/wait.args"
    while :; do
      if [ -f "$D/wait-done.json" ]; then cat "$D/wait-done.json"; exit "$(cat "$D/wait-exit" 2>/dev/null || echo 0)"; fi
      if [ -f "$D/wait-timeout" ]; then echo "Error: wait timed out after 1s: context deadline exceeded" >&2; exit 1; fi
      sleep 0.05
    done
    ;;
  whoami) echo '{}' ;;
  *) echo "Error: unknown command $cmd" >&2; exit 1 ;;
esac
`

// fakeWorld is the fake rex's state directory.
type fakeWorld struct {
	t   *testing.T
	dir string
}

const (
	fakeSession = "session:01a1-fake"
	fakeBlock   = "block:01a1-fake-pane"
)

func newFakeWorld(t *testing.T) *fakeWorld {
	t.Helper()
	dir := t.TempDir()
	w := &fakeWorld{t: t, dir: dir}
	w.write("rex", fakeRexScript)
	if err := os.Chmod(filepath.Join(dir, "rex"), 0o755); err != nil {
		t.Fatal(err)
	}
	// The stream's own connection is the first event a real session stream
	// delivers; it lets a status wait know the stream is live.
	w.write("events.jsonl", "")
	w.event(`{"type":"session_event","payload":{"session_id":"` + fakeSession + `","event":{"type":"client_connected","payload":{"client_id":"client:events"}}}}`)
	w.write("block-"+fakeBlock+".json", fmt.Sprintf(`{"session_id":%q,"block":{"block_id":%q,"creator_name":"com.superlogical.terminal","label":"agent"}}`, fakeSession, fakeBlock))
	w.write("block-agent.json", fmt.Sprintf(`{"session_id":%q,"block":{"block_id":%q,"creator_name":"com.superlogical.terminal","label":"agent"}}`, fakeSession, fakeBlock))
	w.status(`{"records":[]}`)
	w.process(`{"child":{"pid":4242,"name":"claude"},"last_exit":null}`)
	return w
}

func (w *fakeWorld) write(name, content string) {
	w.t.Helper()
	if err := os.WriteFile(filepath.Join(w.dir, name), []byte(content), 0o644); err != nil {
		w.t.Fatal(err)
	}
}

func (w *fakeWorld) status(records string)  { w.write("program_status.json", records) }
func (w *fakeWorld) process(process string) { w.write("process.json", process) }

// event appends one event line.
func (w *fakeWorld) event(line string) {
	w.t.Helper()
	f, err := os.OpenFile(filepath.Join(w.dir, "events.jsonl"), os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		w.t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(line + "\n"); err != nil {
		w.t.Fatal(err)
	}
}

// blockEvent appends a terminal event about the fake pane.
func (w *fakeWorld) blockEvent(name, payload string) {
	w.event(fmt.Sprintf(`{"type":"session_event","payload":{"session_id":%q,"event":{"type":"block_event","payload":{"block_id":%q,"creator_name":"com.superlogical.terminal","name":%q,"payload":%s}}}}`, fakeSession, fakeBlock, name, payload))
}

// statusEvent appends a program_status_changed event for the root record.
func (w *fakeWorld) statusEvent(state, msg string) {
	w.blockEvent("program_status_changed", fmt.Sprintf(`{"id":"","record":{"state":%q,"app":"claude-code","msg":%q,"updated_at":"2026-10-17T12:00:00Z"},"reason":"report"}`, state, msg))
}

func (w *fakeWorld) calls() string {
	b, _ := os.ReadFile(filepath.Join(w.dir, "calls.log"))
	return string(b)
}

// fakeServer connects an in-memory MCP client to a server using the fake.
func fakeServer(t *testing.T, w *fakeWorld, cfg Config) *mcp.ClientSession {
	t.Helper()
	cfg.Rex = &rexcli.Client{Bin: filepath.Join(w.dir, "rex"), Env: []string{"FAKE_REX_DIR=" + w.dir}}
	cfg.Version = "test"
	if cfg.CodeMode == "" {
		cfg.CodeMode = CodeModeOff
	}
	srv := New(cfg)
	ct, st := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = srv.Run(ctx, st) }()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close(); cancel(); srv.Close() })
	return cs
}

// wait calls rex_wait and decodes the result.
func waitCall(t *testing.T, cs *mcp.ClientSession, args map[string]any) (waitOut, map[string]any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "rex_wait", Arguments: args})
	if err != nil {
		t.Fatalf("rex_wait: %v", err)
	}
	text := res.Content[0].(*mcp.TextContent).Text
	if res.IsError {
		t.Fatalf("rex_wait error: %s", text)
	}
	var out waitOut
	var m map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("decode %s: %v", text, err)
	}
	_ = json.Unmarshal([]byte(text), &m)
	return out, m
}

func waitErr(t *testing.T, cs *mcp.ClientSession, args map[string]any) string {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "rex_wait", Arguments: args})
	if err != nil {
		return err.Error()
	}
	if !res.IsError {
		t.Fatalf("expected an error, got %s", res.Content[0].(*mcp.TextContent).Text)
	}
	return res.Content[0].(*mcp.TextContent).Text
}

func statusArgs(extra map[string]any) map[string]any {
	m := map[string]any{"target": fakeBlock, "session": fakeSession, "until": "status", "timeout": "10s"}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

// after runs f once the wait has had time to subscribe and read the state.
func after(d time.Duration, f func()) {
	go func() {
		time.Sleep(d)
		f()
	}()
}

func TestWaitStatusSettlesOnTransition(t *testing.T) {
	w := newFakeWorld(t)
	cs := fakeServer(t, w, Config{})
	w.status(`{"records":[{"state":"working","app":"claude-code","msg":"thinking","updated_at":"2026-10-17T11:59:00Z"}]}`)
	after(300*time.Millisecond, func() {
		// Message updates in the same state are not completion.
		w.statusEvent("working", "editing files")
		w.statusEvent("working", "running tests")
		w.statusEvent("idle", "")
	})
	begin := time.Now()
	out, _ := waitCall(t, cs, statusArgs(nil))
	if !out.Ended || out.Outcome != "status" || out.State != "idle" || out.Already || out.Block != fakeBlock || out.Session != fakeSession {
		t.Fatalf("got %+v", out)
	}
	if time.Since(begin) < 250*time.Millisecond {
		t.Fatalf("ended before the transition: %v", time.Since(begin))
	}
	if out.Record == nil || out.Record.App != "claude-code" {
		t.Fatalf("record missing: %+v", out.Record)
	}
}

func TestWaitStatusAlreadySettled(t *testing.T) {
	w := newFakeWorld(t)
	cs := fakeServer(t, w, Config{})
	w.status(`{"records":[{"state":"done","app":"claude-code","msg":"finished","updated_at":"2026-10-17T11:59:00Z"}]}`)
	out, _ := waitCall(t, cs, statusArgs(nil))
	if !out.Ended || out.Outcome != "status" || out.State != "done" || !out.Already || out.Record.Msg != "finished" {
		t.Fatalf("got %+v", out)
	}
	// A narrower set ignores it and times out, reporting the last state seen.
	out, _ = waitCall(t, cs, statusArgs(map[string]any{"states": []string{"error"}, "timeout": "300ms"}))
	if out.Ended || !out.TimedOut || out.Outcome != "timeout" || out.LastStatus == nil || out.LastStatus.State != "done" {
		t.Fatalf("got %+v", out)
	}
}

// The event stream must be live before the current state is read, or a
// transition between the two is lost. The fake reports working but emits
// the idle event while answering program_status, which only an already
// subscribed stream can see.
func TestWaitStatusSubscribesBeforeChecking(t *testing.T) {
	w := newFakeWorld(t)
	cs := fakeServer(t, w, Config{})
	w.status(`{"records":[{"state":"working","updated_at":"2026-10-17T11:59:00Z"}]}`)
	idle := fmt.Sprintf(`{"type":"session_event","payload":{"session_id":%q,"event":{"type":"block_event","payload":{"block_id":%q,"creator_name":"com.superlogical.terminal","name":"program_status_changed","payload":{"id":"","record":{"state":"idle","updated_at":"2026-10-17T12:00:00Z"},"reason":"report"}}}}}`, fakeSession, fakeBlock)
	w.write("on-program_status.sh", "echo '"+idle+"' >> \"$D/events.jsonl\"\n")
	out, _ := waitCall(t, cs, statusArgs(map[string]any{"timeout": "3s"}))
	if !out.Ended || out.State != "idle" || out.Already {
		t.Fatalf("transition during the state check was lost: %+v", out)
	}
}

func TestWaitStatusCursorIgnoresCurrentState(t *testing.T) {
	w := newFakeWorld(t)
	cs := fakeServer(t, w, Config{})
	// The previous turn left the record idle; a fresh prompt was just sent.
	w.status(`{"records":[{"state":"idle","updated_at":"2026-10-17T11:59:00Z"}]}`)
	ctx := context.Background()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "rex_events", Arguments: map[string]any{"session": fakeSession}})
	if err != nil || res.IsError {
		t.Fatalf("rex_events: %v %v", err, res)
	}
	var ev struct {
		Cursor uint64 `json:"cursor"`
	}
	_ = json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &ev)
	after(300*time.Millisecond, func() {
		w.statusEvent("working", "new turn")
		w.statusEvent("done", "turn finished")
	})
	begin := time.Now()
	out, _ := waitCall(t, cs, statusArgs(map[string]any{"cursor": ev.Cursor}))
	if !out.Ended || out.State != "done" || out.Already || time.Since(begin) < 250*time.Millisecond {
		t.Fatalf("got %+v after %v", out, time.Since(begin))
	}
	if strings.Contains(w.calls(), "program_status") {
		t.Fatal("with a cursor the current state must not be consulted")
	}
}

func TestWaitStatusProcessExitEndsIt(t *testing.T) {
	w := newFakeWorld(t)
	cs := fakeServer(t, w, Config{})
	w.status(`{"records":[{"state":"working","updated_at":"2026-10-17T11:59:00Z"}]}`)
	after(300*time.Millisecond, func() {
		w.blockEvent("program_status_removed", `{"ids":[""],"reason":"process_exit"}`)
		w.blockEvent("child_exited", `{"exit_code":3,"error":"exit status 3"}`)
	})
	out, _ := waitCall(t, cs, statusArgs(nil))
	if !out.Ended || out.Outcome != "removed" || out.Reason != "process_exit" {
		t.Fatalf("got %+v", out)
	}

	// Without a removal event, the exit itself ends the wait with its code.
	w2 := newFakeWorld(t)
	cs2 := fakeServer(t, w2, Config{})
	w2.status(`{"records":[{"state":"working","updated_at":"2026-10-17T11:59:00Z"}]}`)
	after(300*time.Millisecond, func() { w2.blockEvent("child_exited", `{"exit_code":3,"error":"exit status 3"}`) })
	out, _ = waitCall(t, cs2, statusArgs(nil))
	if !out.Ended || out.Outcome != "exited" || out.ExitCode == nil || *out.ExitCode != 3 || out.Reason != "exit status 3" {
		t.Fatalf("got %+v", out)
	}

	// Already exited: no records, no child, last_exit set.
	w3 := newFakeWorld(t)
	cs3 := fakeServer(t, w3, Config{})
	w3.process(`{"last_exit":{"exit_code":5,"error":"exit status 5"},"home":"/Users/x"}`)
	out, _ = waitCall(t, cs3, statusArgs(nil))
	if !out.Ended || out.Outcome != "exited" || !out.Already || out.ExitCode == nil || *out.ExitCode != 5 {
		t.Fatalf("got %+v", out)
	}
}

func TestWaitStatusPaneClosed(t *testing.T) {
	w := newFakeWorld(t)
	cs := fakeServer(t, w, Config{})
	after(300*time.Millisecond, func() {
		w.event(fmt.Sprintf(`{"type":"session_event","payload":{"session_id":%q,"event":{"type":"block_closed","payload":{"block_id":"block:other"}}}}`, fakeSession))
		w.event(fmt.Sprintf(`{"type":"session_event","payload":{"session_id":%q,"event":{"type":"block_closed","payload":{"block_id":%q}}}}`, fakeSession, fakeBlock))
	})
	out, _ := waitCall(t, cs, statusArgs(nil))
	if !out.Ended || out.Outcome != "closed" {
		t.Fatalf("got %+v", out)
	}
}

func TestWaitStatusRecordsAndStates(t *testing.T) {
	w := newFakeWorld(t)
	cs := fakeServer(t, w, Config{})
	// A child record settling does not settle the root record.
	w.status(`{"records":[{"state":"working","updated_at":"2026-10-17T11:59:00Z"},{"id":"build","state":"done","updated_at":"2026-10-17T11:59:30Z"}]}`)
	out, _ := waitCall(t, cs, statusArgs(map[string]any{"timeout": "300ms"}))
	if !out.TimedOut || out.LastStatus == nil || out.LastStatus.State != "working" {
		t.Fatalf("root wait should ignore child records: %+v", out)
	}
	out, _ = waitCall(t, cs, statusArgs(map[string]any{"record": "build"}))
	if !out.Ended || out.RecordID != "build" || out.State != "done" {
		t.Fatalf("named record: %+v", out)
	}
	out, _ = waitCall(t, cs, statusArgs(map[string]any{"record": "*"}))
	if !out.Ended || out.RecordID != "build" {
		t.Fatalf("any record: %+v", out)
	}
	// Events about other panes and other records are ignored; blocked ends
	// the default wait, and a working-only wait sees the start of work.
	w.status(`{"records":[]}`)
	after(300*time.Millisecond, func() {
		w.event(fmt.Sprintf(`{"type":"session_event","payload":{"session_id":%q,"event":{"type":"block_event","payload":{"block_id":"block:other","creator_name":"com.superlogical.terminal","name":"program_status_changed","payload":{"id":"","record":{"state":"idle","updated_at":"x"},"reason":"report"}}}}}`, fakeSession))
		w.blockEvent("program_status_changed", `{"id":"sub","record":{"id":"sub","state":"error","updated_at":"x"},"reason":"report"}`)
		w.blockEvent("program_status_changed", `{"id":"","record":{"state":"blocked","kind":"permission","msg":"Allow Bash?","updated_at":"x"},"reason":"report"}`)
	})
	out, _ = waitCall(t, cs, statusArgs(nil))
	if !out.Ended || out.State != "blocked" || out.Record.Kind != "permission" || out.Record.Msg != "Allow Bash?" {
		t.Fatalf("blocked: %+v", out)
	}
	after(300*time.Millisecond, func() { w.statusEvent("working", "go") })
	out, _ = waitCall(t, cs, statusArgs(map[string]any{"states": []string{"working"}}))
	if !out.Ended || out.State != "working" {
		t.Fatalf("working: %+v", out)
	}
	// The schema rejects unknown states before the handler runs; the
	// handler's own check covers callers that bypass validation.
	msg := waitErr(t, cs, statusArgs(map[string]any{"states": []string{"finished"}}))
	if !strings.Contains(msg, "finished") {
		t.Fatalf("validation: %s", msg)
	}
	if _, err := New(Config{Rex: &rexcli.Client{Bin: "/nonexistent"}}).waitSpec(waitIn{Target: "x", Until: "status", States: []string{"finished"}}); err == nil || !strings.Contains(err.Error(), "unknown state") {
		t.Fatalf("waitSpec validation: %v", err)
	}
	// A target that does not resolve is reported in the result, as exit
	// waits always did, so watches can carry it too.
	out, _ = waitCall(t, cs, map[string]any{"target": "nope", "session": fakeSession, "until": "status"})
	if out.Outcome != "error" || !strings.Contains(out.Error, "not found") || out.Ended {
		t.Fatalf("unknown target: %+v", out)
	}
}

func TestWaitExitKeepsOldBehaviour(t *testing.T) {
	w := newFakeWorld(t)
	cs := fakeServer(t, w, Config{})
	after(200*time.Millisecond, func() {
		w.write("wait-exit", "5")
		w.write("wait-done.json", `{"exit_code":5,"error":"exit status 5"}`)
	})
	out, m := waitCall(t, cs, map[string]any{"target": "agent", "session": fakeSession, "timeout": "7s"})
	if !out.Ended || out.ExitCode == nil || *out.ExitCode != 5 || out.Outcome != "exited" || out.Until != "exit" || m["payload"] == nil {
		t.Fatalf("got %+v", out)
	}
	args, _ := os.ReadFile(filepath.Join(w.dir, "wait.args"))
	if got := strings.TrimSpace(string(args)); got != "-s "+fakeSession+" agent --for 7s --json" {
		t.Fatalf("rex wait args: %q", got)
	}
	if _, ok := m["state"]; ok {
		t.Fatal("exit waits have no status fields")
	}
	// A timeout reported by rex.
	os.Remove(filepath.Join(w.dir, "wait-done.json"))
	w.write("wait-timeout", "")
	out, _ = waitCall(t, cs, map[string]any{"target": "agent", "session": fakeSession, "timeout": "1s"})
	if out.Ended || !out.TimedOut || out.Outcome != "timeout" {
		t.Fatalf("timeout: %+v", out)
	}
	// Status arguments are rejected for exit waits.
	if msg := waitErr(t, cs, map[string]any{"target": "agent", "session": fakeSession, "states": []string{"idle"}}); !strings.Contains(msg, "until=status") {
		t.Fatalf("validation: %s", msg)
	}
}

func TestWaitExitWithoutDeadline(t *testing.T) {
	w := newFakeWorld(t)
	cs := fakeServer(t, w, Config{})
	after(200*time.Millisecond, func() { w.write("wait-done.json", `{"exit_code":0}`) })
	out, _ := waitCall(t, cs, map[string]any{"target": "agent", "session": fakeSession, "timeout": "none"})
	if !out.Ended || out.ExitCode == nil || *out.ExitCode != 0 {
		t.Fatalf("got %+v", out)
	}
	args, _ := os.ReadFile(filepath.Join(w.dir, "wait.args"))
	if strings.Contains(string(args), "--for") {
		t.Fatalf("timeout none must not pass --for: %s", args)
	}
}

// Cancelling the client's request cancels the handler and the rex process
// it started, so nothing keeps running behind a timed-out call.
func TestWaitCancellationStopsRex(t *testing.T) {
	w := newFakeWorld(t)
	cs := fakeServer(t, w, Config{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "rex_wait", Arguments: map[string]any{"target": "agent", "session": fakeSession, "timeout": "none"}})
		done <- err
	}()
	pidFile := filepath.Join(w.dir, "wait.pid")
	var pid int
	for i := 0; i < 100 && pid == 0; i++ {
		if b, err := os.ReadFile(pidFile); err == nil {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		}
		time.Sleep(20 * time.Millisecond)
	}
	if pid == 0 {
		t.Fatal("fake rex wait never started")
	}
	cancel()
	if err := <-done; err == nil {
		t.Fatal("cancelled call should fail")
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); err != nil {
			return // gone
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("rex wait (pid %d) still running after cancellation", pid)
}

// A status wait that is cancelled stops polling the hub and leaves no
// watch behind; the stream itself stays for later calls.
func TestWaitStatusCancellation(t *testing.T) {
	w := newFakeWorld(t)
	cs := fakeServer(t, w, Config{})
	w.status(`{"records":[{"state":"working","updated_at":"x"}]}`)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "rex_wait", Arguments: statusArgs(map[string]any{"timeout": "none"})})
		done <- err
	}()
	time.Sleep(400 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancelled call should fail")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not return after cancellation")
	}
	_, m := waitCall(t, cs, map[string]any{"list": true})
	if ws, _ := m["watches"].([]any); len(ws) != 0 {
		t.Fatalf("foreground waits must not leave watches: %v", ws)
	}
}

func TestWatchResumeAndCancel(t *testing.T) {
	w := newFakeWorld(t)
	cs := fakeServer(t, w, Config{})
	w.status(`{"records":[{"state":"working","msg":"step 1","updated_at":"x"}]}`)
	out, _ := waitCall(t, cs, statusArgs(map[string]any{"timeout": "10m", "return_after": "300ms"}))
	if !out.Pending || out.Watch == "" || out.Ended || out.LastStatus == nil || out.LastStatus.Msg != "step 1" || out.Deadline == "" {
		t.Fatalf("expected pending: %+v", out)
	}
	id := out.Watch
	// Progress is visible while pending.
	w.statusEvent("working", "step 2")
	time.Sleep(200 * time.Millisecond)
	out, _ = waitCall(t, cs, map[string]any{"watch": id, "return_after": "200ms"})
	if !out.Pending || out.Watch != id || out.LastStatus == nil || out.LastStatus.Msg != "step 2" {
		t.Fatalf("resume while running: %+v", out)
	}
	_, m := waitCall(t, cs, map[string]any{"list": true})
	ws, _ := m["watches"].([]any)
	if len(ws) != 1 || ws[0].(map[string]any)["running"] != true {
		t.Fatalf("list: %v", m)
	}
	// The condition is met while nobody is waiting; the result is kept.
	w.statusEvent("done", "all green")
	time.Sleep(300 * time.Millisecond)
	out, _ = waitCall(t, cs, map[string]any{"watch": id, "return_after": "5s"})
	if out.Pending || !out.Ended || out.State != "done" || out.Watch != id || out.Record.Msg != "all green" {
		t.Fatalf("resume after completion: %+v", out)
	}
	// Resuming again returns the same result until it expires.
	out, _ = waitCall(t, cs, map[string]any{"watch": id})
	if !out.Ended || out.State != "done" {
		t.Fatalf("second resume: %+v", out)
	}
	if msg := waitErr(t, cs, map[string]any{"watch": "w999"}); !strings.Contains(msg, "no watch") {
		t.Fatalf("unknown watch: %s", msg)
	}

	// Cancel a running watch.
	out, _ = waitCall(t, cs, statusArgs(map[string]any{"timeout": "none", "return_after": "100ms"}))
	if !out.Pending {
		t.Fatalf("expected pending: %+v", out)
	}
	out, _ = waitCall(t, cs, map[string]any{"watch": out.Watch, "cancel": true})
	if out.Outcome != "cancelled" || out.Ended {
		t.Fatalf("cancel: %+v", out)
	}
	_, m = waitCall(t, cs, map[string]any{"list": true})
	if ws, _ := m["watches"].([]any); len(ws) != 1 {
		t.Fatalf("cancelled watch should be gone, finished one kept: %v", m["watches"])
	}
	// A watch's timeout is reported like a foreground timeout.
	out, _ = waitCall(t, cs, statusArgs(map[string]any{"timeout": "400ms", "return_after": "100ms"}))
	if !out.Pending {
		t.Fatalf("expected pending: %+v", out)
	}
	out, _ = waitCall(t, cs, map[string]any{"watch": out.Watch, "return_after": "3s"})
	if !out.TimedOut || out.Outcome != "timeout" || out.Pending {
		t.Fatalf("watch timeout: %+v", out)
	}
	if msg := waitErr(t, cs, statusArgs(map[string]any{"return_after": "none"})); !strings.Contains(msg, "finite") {
		t.Fatalf("return_after validation: %s", msg)
	}
}

// A watch keeps running when the client gives up on the call that started
// it; that is the point of a watch.
func TestWatchSurvivesClientCancel(t *testing.T) {
	w := newFakeWorld(t)
	cs := fakeServer(t, w, Config{})
	w.status(`{"records":[{"state":"working","updated_at":"x"}]}`)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "rex_wait", Arguments: statusArgs(map[string]any{"timeout": "10m", "return_after": "10s"})})
		done <- err
	}()
	time.Sleep(300 * time.Millisecond)
	cancel()
	<-done
	_, m := waitCall(t, cs, map[string]any{"list": true})
	ws, _ := m["watches"].([]any)
	if len(ws) != 1 {
		t.Fatalf("watch should survive: %v", m)
	}
	id := ws[0].(map[string]any)["watch"].(string)
	w.statusEvent("idle", "")
	out, _ := waitCall(t, cs, map[string]any{"watch": id, "return_after": "5s"})
	if !out.Ended || out.State != "idle" {
		t.Fatalf("resume: %+v", out)
	}
}

func TestEventsWaitAcceptsLongAndUnlimited(t *testing.T) {
	w := newFakeWorld(t)
	cs := fakeServer(t, w, Config{})
	ctx := context.Background()
	first, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "rex_events", Arguments: map[string]any{"session": fakeSession}})
	if err != nil || first.IsError {
		t.Fatalf("rex_events: %v", err)
	}
	var ev struct {
		Cursor uint64 `json:"cursor"`
	}
	_ = json.Unmarshal([]byte(first.Content[0].(*mcp.TextContent).Text), &ev)
	for _, wait := range []string{"15m", "none"} {
		after(200*time.Millisecond, func() { w.blockEvent("bell", `{}`) })
		begin := time.Now()
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "rex_events", Arguments: map[string]any{"session": fakeSession, "cursor": ev.Cursor, "wait": wait, "name": "bell"}})
		if err != nil || res.IsError {
			t.Fatalf("wait %s: %v %v", wait, err, res)
		}
		var got struct {
			Cursor uint64 `json:"cursor"`
			Events []any  `json:"events"`
		}
		_ = json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &got)
		if len(got.Events) != 1 || time.Since(begin) > 5*time.Second {
			t.Fatalf("wait %s: %v after %v", wait, got, time.Since(begin))
		}
		ev.Cursor = got.Cursor
	}
}

// Progress notifications flow to a client that asked for them.
func TestWaitProgressNotifications(t *testing.T) {
	old := progressInterval
	progressInterval = 100 * time.Millisecond
	defer func() { progressInterval = old }()
	w := newFakeWorld(t)
	cfg := Config{Rex: &rexcli.Client{Bin: filepath.Join(w.dir, "rex"), Env: []string{"FAKE_REX_DIR=" + w.dir}}, Version: "test", CodeMode: CodeModeOff}
	srv := New(cfg)
	ct, st := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Run(ctx, st) }()
	got := make(chan string, 64)
	client := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "0"}, &mcp.ClientOptions{
		ProgressNotificationHandler: func(_ context.Context, r *mcp.ProgressNotificationClientRequest) { got <- r.Params.Message },
	})
	cs, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	after(500*time.Millisecond, func() { w.write("wait-done.json", `{"exit_code":0}`) })
	params := &mcp.CallToolParams{Name: "rex_wait", Arguments: map[string]any{"target": "agent", "session": fakeSession, "timeout": "none"}}
	params.SetProgressToken("tok-1")
	if _, err := cs.CallTool(ctx, params); err != nil {
		t.Fatal(err)
	}
	select {
	case msg := <-got:
		if !strings.Contains(msg, "waiting for agent") {
			t.Fatalf("progress message: %s", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no progress notification")
	}
}

// TestWaitLongFake is the opt-in test for a wait longer than a minute,
// against the fake, so it proves this server has no cap of its own.
func TestWaitLongFake(t *testing.T) {
	if os.Getenv("REX_MCP_LONG_TESTS") == "" {
		t.Skip("set REX_MCP_LONG_TESTS=1 to run waits longer than a minute")
	}
	w := newFakeWorld(t)
	cs := fakeServer(t, w, Config{})
	w.status(`{"records":[{"state":"working","updated_at":"x"}]}`)
	after(70*time.Second, func() { w.statusEvent("done", "late") })
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	begin := time.Now()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "rex_wait", Arguments: statusArgs(map[string]any{"timeout": "5m"})})
	if err != nil || res.IsError {
		t.Fatalf("long wait: %v %v", err, res)
	}
	var out waitOut
	_ = json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &out)
	if !out.Ended || out.State != "done" || time.Since(begin) < 69*time.Second {
		t.Fatalf("got %+v after %v", out, time.Since(begin))
	}
}

func TestInnermostAndExitCode(t *testing.T) {
	name, payload := innermost(json.RawMessage(`{"type":"session_event","payload":{"session_id":"s","event":{"type":"block_event","payload":{"block_id":"b","name":"child_exited","payload":{"exit_code":2,"error":"exit status 2"}}}}}`))
	if name != "child_exited" || exitCodeOf(payload) == nil || *exitCodeOf(payload) != 2 {
		t.Fatalf("%s %s", name, payload)
	}
	name, payload = innermost(json.RawMessage(`{"type":"session_event","payload":{"session_id":"s","event":{"type":"block_closed","payload":{"block_id":"b"}}}}`))
	if name != "block_closed" || !strings.Contains(string(payload), "block_id") {
		t.Fatalf("%s %s", name, payload)
	}
	name, _ = innermost(json.RawMessage(`{"type":"session_created","payload":{"session_id":"s"}}`))
	if name != "session_created" {
		t.Fatal(name)
	}
	if exitCodeOf(json.RawMessage(`7`)) == nil || exitCodeOf(json.RawMessage(`null`)) != nil {
		t.Fatal("exitCodeOf")
	}
}
