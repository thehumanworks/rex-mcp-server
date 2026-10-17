package server

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/thehumanworks/rex-mcp-server/internal/rexcli"
)

// live connects an in-memory MCP client to a server backed by the real rex
// CLI. It skips when no Rex server answers.
func live(t *testing.T) (*mcp.ClientSession, func(args ...string) []byte) {
	t.Helper()
	return liveWith(t, Config{})
}

func liveWith(t *testing.T, cfg Config) (*mcp.ClientSession, func(args ...string) []byte) {
	t.Helper()
	if _, err := exec.LookPath("rex"); err != nil {
		t.Skip("rex not installed")
	}
	if err := exec.Command("rex", "whoami", "--json").Run(); err != nil {
		t.Skip("no Rex server reachable")
	}
	cli := &rexcli.Client{}
	cfg.Rex, cfg.Version = cli, "test"
	srv := New(cfg)
	ct, st := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = srv.Run(ctx, st) }()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	cs, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close(); cancel() })
	run := func(args ...string) []byte {
		out, err := cli.Run(context.Background(), args...)
		if err != nil {
			t.Fatalf("rex %v: %v", args, err)
		}
		return out
	}
	return cs, run
}

func call(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if args == nil {
		args = map[string]any{} // the SDK applies schema defaults into the map
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	text := res.Content[0].(*mcp.TextContent).Text
	if res.IsError {
		t.Fatalf("%s returned error: %s", name, text)
	}
	var m map[string]any
	if json.Unmarshal([]byte(text), &m) != nil {
		m = map[string]any{"text": text}
	}
	return m
}

func callErr(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) string {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return err.Error()
	}
	if !res.IsError {
		t.Fatalf("%s: expected error, got %s", name, res.Content[0].(*mcp.TextContent).Text)
	}
	return res.Content[0].(*mcp.TextContent).Text
}

func TestLiveEndToEnd(t *testing.T) {
	cs, _ := live(t)
	ctx := context.Background()

	// Surface checks.
	tools, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(tools.Tools) != 14 {
		t.Errorf("want 14 tools, got %d", len(tools.Tools))
	}
	if !strings.Contains(cs.InitializeResult().Instructions, "Rex is a terminal multiplexer") {
		t.Error("instructions missing")
	}
	prompts, _ := cs.ListPrompts(ctx, nil)
	if len(prompts.Prompts) != 5 {
		t.Errorf("want 5 prompts, got %d", len(prompts.Prompts))
	}
	res, _ := cs.ListResources(ctx, nil)
	tmpl, _ := cs.ListResourceTemplates(ctx, nil)
	if len(res.Resources) != 5 || len(tmpl.ResourceTemplates) != 4 {
		t.Errorf("want 5 resources and 4 templates, got %d/%d", len(res.Resources), len(tmpl.ResourceTemplates))
	}

	// whoami + inspect.
	who := call(t, cs, "rex_whoami", nil)
	if who["whoami"] == nil {
		t.Fatalf("whoami: %v", who)
	}
	call(t, cs, "rex_inspect", map[string]any{"what": "sessions"})
	call(t, cs, "rex_inspect", map[string]any{"what": "hosts"})
	hosts := call(t, cs, "rex_hosts", nil)
	if hosts["home"] == nil || hosts["hosts"] == nil {
		t.Errorf("rex_hosts: %v", hosts)
	}
	call(t, cs, "rex_hosts", map[string]any{"action": "check"})
	call(t, cs, "rex_inspect", map[string]any{"what": "block_types"})
	call(t, cs, "rex_inspect", map[string]any{"what": "server"})

	// Scratch session.
	label := "mcp-test-" + time.Now().Format("150405")
	created := call(t, cs, "rex_session", map[string]any{"action": "create", "label": label, "cwd": "/tmp"})
	sid, _ := created["session_id"].(string)
	if sid == "" {
		t.Fatalf("create: %v", created)
	}
	t.Cleanup(func() { call(t, cs, "rex_session", map[string]any{"action": "kill", "sessions": []string{sid}}) })
	firstBlock, _ := created["block_id"].(string)

	// Events: start a stream before making changes.
	ev0 := call(t, cs, "rex_events", map[string]any{"scope": "session", "session": sid})
	cursor := ev0["cursor"]
	if ev0["started"] != true {
		t.Errorf("expected started stream: %v", ev0)
	}

	// Run with wait in a new tab.
	run := call(t, cs, "rex_run", map[string]any{"session": sid, "placement": "tab", "tab_label": "echo", "command": []string{"sh", "-c", "echo hello-from-mcp; exit 3"}, "wait": "20s", "focus": false})
	if run["exit_code"] != float64(3) || !strings.Contains(run["screen"].(string), "hello-from-mcp") {
		t.Errorf("run+wait: %v", run)
	}
	runBlock := run["block_id"].(string)

	// Events should have seen the new window and child exit.
	ev1 := call(t, cs, "rex_events", map[string]any{"scope": "session", "session": sid, "cursor": cursor, "name": "child_exited", "wait": "5s"})
	if evs, _ := ev1["events"].([]any); len(evs) == 0 {
		t.Errorf("no child_exited event: %v", ev1)
	}

	// Split beside the first block, running a shell.
	split := call(t, cs, "rex_run", map[string]any{"session": sid, "placement": "split", "anchor": firstBlock, "direction": "below", "ratio": 40, "label": "shell", "focus": false})
	shellBlock := split["block_id"].(string)
	time.Sleep(800 * time.Millisecond)

	// Send text and capture.
	call(t, cs, "rex_send", map[string]any{"session": sid, "block": shellBlock, "text": "echo sent-$((40+2))", "enter": true})
	deadline := time.Now().Add(8 * time.Second)
	var screen string
	for time.Now().Before(deadline) {
		cap := call(t, cs, "rex_capture", map[string]any{"session": sid, "block": shellBlock})
		screen = cap["text"].(string)
		if strings.Contains(screen, "sent-42") {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	if !strings.Contains(screen, "sent-42") || !strings.Contains(screen, "pane info") {
		t.Errorf("capture: %q", screen)
	}

	// Inspect with processes.
	ins := call(t, cs, "rex_inspect", map[string]any{"what": "session", "session": sid, "with_process": true})
	sum := ins["summary"].(map[string]any)
	if len(sum["windows"].([]any)) != 2 {
		t.Errorf("want 2 windows: %v", sum)
	}
	bi := call(t, cs, "rex_inspect", map[string]any{"what": "block", "session": sid, "block": shellBlock})
	if bi["methods"] == nil {
		t.Errorf("block inspect: %v", bi)
	}

	// Layout: rename, zoom, focus, swap, move, tab_move, close.
	call(t, cs, "rex_layout", map[string]any{"action": "rename", "session": sid, "target": shellBlock, "label": "renamed"})
	call(t, cs, "rex_layout", map[string]any{"action": "rename", "kind": "window", "session": sid, "target": "2", "label": "tab-two"})
	call(t, cs, "rex_layout", map[string]any{"action": "zoom", "session": sid, "target": shellBlock, "zoom": "on"})
	call(t, cs, "rex_layout", map[string]any{"action": "zoom", "session": sid, "target": shellBlock, "zoom": "off"})
	call(t, cs, "rex_layout", map[string]any{"action": "focus", "session": sid, "target": firstBlock})
	call(t, cs, "rex_layout", map[string]any{"action": "swap", "session": sid, "target": firstBlock, "other": shellBlock})
	call(t, cs, "rex_layout", map[string]any{"action": "move", "session": sid, "target": runBlock, "direction": "right", "anchor": firstBlock, "ratio": 30})
	call(t, cs, "rex_layout", map[string]any{"action": "tab_move", "session": sid, "target": "1", "index": 1})
	call(t, cs, "rex_layout", map[string]any{"action": "close", "session": sid, "target": runBlock})

	// Wait on a block that exits.
	w := call(t, cs, "rex_run", map[string]any{"session": sid, "placement": "split", "anchor": firstBlock, "command": []string{"sleep", "1"}, "focus": false})
	wait := call(t, cs, "rex_wait", map[string]any{"session": sid, "target": w["block_id"], "timeout": "15s"})
	if wait["ended"] != true || wait["exit_code"] != float64(0) {
		t.Errorf("wait: %v", wait)
	}
	// Wait timeout on a shell.
	wt := call(t, cs, "rex_wait", map[string]any{"session": sid, "target": shellBlock, "timeout": "1s"})
	if wt["timed_out"] != true {
		t.Errorf("wait timeout: %v", wt)
	}

	// API.
	call(t, cs, "rex_api", map[string]any{"op": "list"})
	d := call(t, cs, "rex_api", map[string]any{"op": "describe", "method": "session.view"})
	if d["name"] == nil && d["method"] == nil && len(d) == 0 {
		t.Errorf("describe: %v", d)
	}
	view := call(t, cs, "rex_api", map[string]any{"op": "call", "method": "session.view", "session": sid, "args": map[string]any{"session_id": sid}})
	if view["session_id"] != sid {
		t.Errorf("session.view: %v", view)
	}
	bd := call(t, cs, "rex_api", map[string]any{"op": "describe", "method": "process", "session": sid, "block": shellBlock})
	if bd["schema"] == nil {
		t.Errorf("block describe: %v", bd)
	}
	callErr(t, cs, "rex_api", map[string]any{"op": "describe", "method": "nope", "session": sid, "block": shellBlock})
	pwd := call(t, cs, "rex_api", map[string]any{"op": "call", "method": "pwd", "session": sid, "block": shellBlock})
	if pwd == nil {
		t.Error("pwd empty")
	}

	// Do: Lua script.
	lua := call(t, cs, "rex_do", map[string]any{"script": "return 40 + 2", "session": sid})
	if lua["result"] != float64(42) {
		t.Errorf("lua: %v", lua)
	}

	// Client listing works even with no app.
	call(t, cs, "rex_client", map[string]any{"action": "list"})

	// Session rename and move.
	call(t, cs, "rex_session", map[string]any{"action": "rename", "session": sid, "label": label + "-r"})
	call(t, cs, "rex_session", map[string]any{"action": "move", "session": sid, "index": 99})

	// Resources.
	for _, uri := range []string{"rex://skill", "rex://api", "rex://api/session.view", "rex://sessions", "rex://session/" + sid, "rex://session/" + sid + "/block/" + shellBlock + "/screen"} {
		rr, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: uri})
		if err != nil || len(rr.Contents) == 0 || rr.Contents[0].Text == "" {
			t.Errorf("read %s: %v", uri, err)
		}
	}
	if _, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: "rex://api/no.such.method"}); err == nil {
		t.Error("expected not found")
	}

	// Subscribe then trigger a change; expect a notification.
	got := make(chan string, 16)
	client2 := mcp.NewClient(&mcp.Implementation{Name: "sub", Version: "0"}, &mcp.ClientOptions{
		ResourceUpdatedHandler: func(_ context.Context, r *mcp.ResourceUpdatedNotificationRequest) { got <- r.Params.URI },
	})
	srv2 := New(Config{Rex: &rexcli.Client{}, Version: "test"})
	ct2, st2 := mcp.NewInMemoryTransports()
	ctx2, cancel2 := context.WithCancel(ctx)
	defer cancel2()
	go func() { _ = srv2.Run(ctx2, st2) }()
	cs2, err := client2.Connect(ctx2, ct2, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs2.Close()
	if err := cs2.Subscribe(ctx, &mcp.SubscribeParams{URI: "rex://session/" + sid}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	call(t, cs, "rex_layout", map[string]any{"action": "rename", "session": sid, "target": shellBlock, "label": "poke"})
	select {
	case u := <-got:
		if !strings.HasPrefix(u, "rex://session/"+sid) {
			t.Errorf("unexpected uri %s", u)
		}
	case <-time.After(5 * time.Second):
		t.Error("no resource update notification")
	}
	_ = cs2.Unsubscribe(ctx, &mcp.UnsubscribeParams{URI: "rex://session/" + sid})

	// Prompts.
	p, err := cs.GetPrompt(ctx, &mcp.GetPromptParams{Name: "run-and-report", Arguments: map[string]string{"command": "go test ./..."}})
	if err != nil || len(p.Messages) != 1 {
		t.Errorf("prompt: %v", err)
	}
	if _, err := cs.GetPrompt(ctx, &mcp.GetPromptParams{Name: "rex-guide"}); err != nil {
		t.Errorf("rex-guide: %v", err)
	}

	// Error handling.
	msg := callErr(t, cs, "rex_capture", map[string]any{"session": sid, "block": "block:00000000-0000-0000-0000-000000000000"})
	if !strings.Contains(msg, "rex_inspect") {
		t.Errorf("not-found hint missing: %s", msg)
	}
	callErr(t, cs, "rex_send", map[string]any{"session": sid, "block": shellBlock})
	callErr(t, cs, "rex_session", map[string]any{"action": "kill"})

	// Events status/stop.
	st := call(t, cs, "rex_events", map[string]any{"status": true})
	if st["streams"] == nil {
		t.Errorf("status: %v", st)
	}
	call(t, cs, "rex_events", map[string]any{"scope": "session", "session": sid, "stop": true})
}

func TestDefaultsRefuseOwnPane(t *testing.T) {
	s := New(Config{Rex: &rexcli.Client{Bin: "/nonexistent"}, Session: "session:x", Block: "block:me"})
	ct, st := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = s.Run(ctx, st) }()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "0"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	if !strings.Contains(cs.InitializeResult().Instructions, "session:x") {
		t.Error("instructions should mention the default session")
	}
	msg := callErr(t, cs, "rex_send", map[string]any{"text": "ls", "enter": true})
	if !strings.Contains(msg, "own pane") {
		t.Errorf("want own-pane refusal, got %s", msg)
	}
}

// TestLiveRemoteHost drives a saved host end to end through its label. It
// needs a real host: set REX_MCP_TEST_HOST to a label from rex hosts that
// is reachable from here. It creates one scratch session on that host and
// kills it; nothing else there is touched.
func TestLiveRemoteHost(t *testing.T) {
	host := os.Getenv("REX_MCP_TEST_HOST")
	if host == "" {
		t.Skip("REX_MCP_TEST_HOST not set: no saved host to test against")
	}
	cs, _ := liveWith(t, Config{Session: "session:not-on-the-remote", Block: "block:not-on-the-remote"})

	hosts := call(t, cs, "rex_hosts", nil)
	found := false
	for _, h := range hosts["hosts"].([]any) {
		if strings.EqualFold(h.(map[string]any)["label"].(string), host) {
			found = true
		}
	}
	if !found {
		t.Fatalf("%q is not a saved host: %v", host, hosts["hosts"])
	}
	chk := call(t, cs, "rex_hosts", map[string]any{"action": "check", "labels": []string{host}})
	if r, _ := chk["reachable"].([]any); len(r) != 1 {
		t.Fatalf("%q is not reachable: %v", host, chk)
	}

	who := call(t, cs, "rex_whoami", map[string]any{"server": host})
	if who["remote"] != true {
		t.Errorf("whoami: %v", who)
	}
	// The local defaults are not applied there.
	if msg := callErr(t, cs, "rex_capture", map[string]any{"server": host}); !strings.Contains(msg, "session is required when server is set") {
		t.Errorf("capture without IDs: %s", msg)
	}

	label := "mcp-remote-" + time.Now().Format("150405")
	created := call(t, cs, "rex_session", map[string]any{"server": host, "action": "create", "label": label, "cwd": "/tmp"})
	sid, _ := created["session_id"].(string)
	bid, _ := created["block_id"].(string)
	if sid == "" || bid == "" || created["server"] != host {
		t.Fatalf("create: %v", created)
	}
	t.Cleanup(func() {
		call(t, cs, "rex_session", map[string]any{"server": host, "action": "kill", "sessions": []string{sid}})
	})

	split := call(t, cs, "rex_run", map[string]any{"server": host, "session": sid, "placement": "split", "anchor": bid, "direction": "below", "ratio": 40, "label": "monitor", "command": []string{"sh", "-c", "echo remote-ok; sleep 30"}, "focus": false})
	mon, _ := split["block_id"].(string)
	if mon == "" || split["server"] != host {
		t.Fatalf("split: %v", split)
	}
	deadline := time.Now().Add(8 * time.Second)
	var screen string
	for time.Now().Before(deadline) {
		cap := call(t, cs, "rex_capture", map[string]any{"server": host, "session": sid, "block": mon})
		screen = cap["text"].(string)
		if strings.Contains(screen, "remote-ok") {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	if !strings.Contains(screen, "remote-ok") {
		t.Errorf("capture on %s: %q", host, screen)
	}
	ins := call(t, cs, "rex_inspect", map[string]any{"server": host, "what": "session", "session": sid, "with_process": true})
	if sum, _ := ins["summary"].(map[string]any); sum == nil || len(sum["windows"].([]any)) != 1 || ins["server"] != host {
		t.Errorf("inspect: %v", ins)
	}
	sessions := call(t, cs, "rex_inspect", map[string]any{"server": host, "what": "sessions"})
	if sessions["server"] != host {
		t.Errorf("sessions: %v", sessions)
	}
	call(t, cs, "rex_layout", map[string]any{"server": host, "session": sid, "action": "close", "target": mon})
}
