package server

import (
	"os"
	"strings"
	"testing"
	"time"
)

// Live wait tests run against the real rex CLI and Rex server (they skip
// when none answers), in a scratch session that is killed afterwards. They
// are the integration evidence for until=status: the fake-rex tests in
// wait_test.go cover the logic, these show Rex delivers the events and
// state the logic relies on.

// osc7501 is a shell snippet reporting one status (msg is base64).
func osc7501(pairs string) string {
	return `printf '\033]7501;` + pairs + `\033\\'; `
}

func liveSession(t *testing.T, prefix string) (string, func(args map[string]any) map[string]any) {
	t.Helper()
	cs, _ := live(t)
	label := prefix + time.Now().Format("150405")
	created := call(t, cs, "rex_session", map[string]any{"action": "create", "label": label, "cwd": "/tmp"})
	sid, _ := created["session_id"].(string)
	if sid == "" {
		t.Fatalf("create: %v", created)
	}
	t.Cleanup(func() { call(t, cs, "rex_session", map[string]any{"action": "kill", "sessions": []string{sid}}) })
	return sid, func(args map[string]any) map[string]any {
		name := args["tool"].(string)
		delete(args, "tool")
		args["session"] = sid
		return call(t, cs, name, args)
	}
}

func TestLiveWaitStatus(t *testing.T) {
	sid, do := liveSession(t, "mcp-wait-")
	_ = sid
	// A program that behaves like an agent: reports working, then done two
	// seconds later, and keeps running after that.
	script := osc7501("state=working:app=fake-agent:msg=dGhpbmtpbmc=") + "sleep 2; " + osc7501("state=done:app=fake-agent:msg=ZmluaXNoZWQ=") + "sleep 15"
	run := do(map[string]any{"tool": "rex_run", "placement": "tab", "command": []string{"sh", "-c", script}, "focus": false})
	block := run["block_id"].(string)

	begin := time.Now()
	w := do(map[string]any{"tool": "rex_wait", "target": block, "until": "status", "timeout": "20s"})
	if w["ended"] != true || w["outcome"] != "status" || w["state"] != "done" {
		t.Fatalf("status wait: %v", w)
	}
	rec, _ := w["record"].(map[string]any)
	if rec["msg"] != "finished" || rec["app"] != "fake-agent" || w["block"] != block {
		t.Fatalf("record: %v", w)
	}
	if w["already"] != true && time.Since(begin) < 1500*time.Millisecond {
		t.Fatalf("done reported too early: %v after %v", w, time.Since(begin))
	}
	// The process is still alive: status completion is not process exit.
	proc := do(map[string]any{"tool": "rex_api", "op": "call", "block": block, "method": "process"})
	if proc["child"] == nil {
		t.Fatalf("program should still be running: %v", proc)
	}
	// Asking again finds the settled state without waiting.
	w = do(map[string]any{"tool": "rex_wait", "target": block, "until": "status", "timeout": "5s"})
	if w["already"] != true || w["state"] != "done" {
		t.Fatalf("already settled: %v", w)
	}
	// Waiting for a state that never comes times out and shows the last
	// record; done survives in the terminal's records.
	w = do(map[string]any{"tool": "rex_wait", "target": block, "until": "status", "states": []string{"idle"}, "timeout": "1s"})
	if w["timed_out"] != true || w["outcome"] != "timeout" {
		t.Fatalf("narrow states: %v", w)
	}
	if last, _ := w["last_status"].(map[string]any); last == nil || last["state"] != "done" {
		t.Fatalf("last_status: %v", w)
	}

	// A watch outlives the call that started it, and the program's exit
	// ends a status wait that was still pending.
	w = do(map[string]any{"tool": "rex_wait", "target": block, "until": "status", "states": []string{"idle"}, "timeout": "2m", "return_after": "500ms"})
	if w["pending"] != true || w["watch"] == nil {
		t.Fatalf("expected pending: %v", w)
	}
	id := w["watch"].(string)
	w = do(map[string]any{"tool": "rex_wait", "watch": id, "return_after": "40s"})
	if w["ended"] != true || w["outcome"] != "exited" || w["exit_code"] != float64(0) || w["watch"] != id {
		t.Fatalf("exit ends the status wait: %v", w)
	}
	lst := do(map[string]any{"tool": "rex_wait", "list": true})
	if ws, _ := lst["watches"].([]any); len(ws) != 1 || ws[0].(map[string]any)["running"] != false {
		t.Fatalf("list: %v", lst)
	}

	// Message updates while working do not end the wait; blocked does.
	script = osc7501("state=working:msg=b25l") + "sleep 1; " + osc7501("state=working:msg=dHdv") + "sleep 1; " + osc7501("state=blocked:kind=permission:msg=QWxsb3c/") + "sleep 10"
	run = do(map[string]any{"tool": "rex_run", "placement": "tab", "command": []string{"sh", "-c", script}, "focus": false})
	block = run["block_id"].(string)
	begin = time.Now()
	w = do(map[string]any{"tool": "rex_wait", "target": block, "until": "status", "timeout": "20s"})
	if w["state"] != "blocked" || time.Since(begin) < 1500*time.Millisecond {
		t.Fatalf("blocked: %v after %v", w, time.Since(begin))
	}
	if rec, _ := w["record"].(map[string]any); rec["kind"] != "permission" || rec["msg"] != "Allow?" {
		t.Fatalf("blocked record: %v", w)
	}

	// Exit waits are unchanged, and timeout=none works against rex.
	run = do(map[string]any{"tool": "rex_run", "placement": "tab", "command": []string{"sh", "-c", "sleep 1; exit 4"}, "focus": false})
	w = do(map[string]any{"tool": "rex_wait", "target": run["block_id"], "timeout": "none"})
	if w["ended"] != true || w["exit_code"] != float64(4) || w["outcome"] != "exited" || w["until"] != "exit" {
		t.Fatalf("exit wait: %v", w)
	}
	if _, has := w["state"]; has {
		t.Fatalf("exit wait carries no status: %v", w)
	}
}

// TestLiveWaitLong proves a wait longer than a minute completes through
// this server when the client allows it. Opt in with REX_MCP_LONG_TESTS=1.
func TestLiveWaitLong(t *testing.T) {
	if os.Getenv("REX_MCP_LONG_TESTS") == "" {
		t.Skip("set REX_MCP_LONG_TESTS=1 to run waits longer than a minute")
	}
	_, do := liveSession(t, "mcp-long-")
	run := do(map[string]any{"tool": "rex_run", "placement": "tab", "command": []string{"sh", "-c", "sleep 70"}, "focus": false})
	begin := time.Now()
	w := do(map[string]any{"tool": "rex_wait", "target": run["block_id"], "timeout": "3m"})
	if w["ended"] != true || w["exit_code"] != float64(0) || time.Since(begin) < 65*time.Second {
		t.Fatalf("long exit wait: %v after %v", w, time.Since(begin))
	}
	// And an events wait of the same length, held open by the hub.
	run = do(map[string]any{"tool": "rex_run", "placement": "tab", "command": []string{"sh", "-c", "sleep 65"}, "focus": false})
	ev := do(map[string]any{"tool": "rex_events"})
	begin = time.Now()
	ev = do(map[string]any{"tool": "rex_events", "cursor": ev["cursor"], "wait": "3m", "name": "child_exited", "block": run["block_id"]})
	if evs, _ := ev["events"].([]any); len(evs) != 1 || time.Since(begin) < 60*time.Second {
		t.Fatalf("long events wait: %v after %v", ev, time.Since(begin))
	}
	if msg, _ := ev["stream_error"].(string); strings.TrimSpace(msg) != "" {
		t.Fatalf("stream error: %s", msg)
	}
}
