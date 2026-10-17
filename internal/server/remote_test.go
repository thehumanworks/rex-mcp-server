package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/thehumanworks/rex-mcp-server/internal/rexcli"
)

// connect serves cfg over an in-memory transport and returns a client.
func connect(t *testing.T, cfg Config) *mcp.ClientSession {
	t.Helper()
	if cfg.Version == "" {
		cfg.Version = "test"
	}
	s := New(cfg)
	ct, st := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = s.Run(ctx, st) }()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "0"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close(); cancel() })
	return cs
}

// located is a server that runs inside pane block:me of session:x, like an
// agent started in a Rex pane.
func located(t *testing.T) (*mcp.ClientSession, *fakeRex) {
	t.Helper()
	cli, f := newFake(t)
	return connect(t, Config{Rex: cli, Session: "session:x", Block: "block:me"}), f
}

func TestHostsTool(t *testing.T) {
	cs, f := located(t)

	hosts := call(t, cs, "rex_hosts", nil)
	c := f.one()
	if c.joined() != "hosts --json" || c.Server != "" {
		t.Errorf("hosts list ran %q on server %q", c.joined(), c.Server)
	}
	var labels []string
	for _, h := range hosts["hosts"].([]any) {
		labels = append(labels, h.(map[string]any)["label"].(string))
	}
	if strings.Join(labels, ",") != fakeHostDown+","+fakeHostOK {
		t.Errorf("labels: %v", labels)
	}
	if hint, _ := hosts["hint"].(string); !strings.Contains(hint, "server=<label>") || !strings.Contains(hint, "rex_session action=create") {
		t.Errorf("hint: %q", hint)
	}
	if home := hosts["home"].(map[string]any); home["this_machine"] != true {
		t.Errorf("home: %v", home)
	}

	// The hosts list is the user's own: a server argument does not reroute it.
	f.reset()
	call(t, cs, "rex_hosts", map[string]any{"server": fakeHostOK})
	if c := f.one(); c.Server != "" {
		t.Errorf("hosts list honoured server=%q", c.Server)
	}

	f.reset()
	chk := call(t, cs, "rex_hosts", map[string]any{"action": "check", "labels": []string{fakeHostOK}})
	if c := f.one(); c.joined() != "hosts check studio --json" {
		t.Errorf("check ran %q", c.joined())
	}
	if r, _ := chk["reachable"].([]any); len(r) != 1 || r[0] != fakeHostOK {
		t.Errorf("reachable: %v", chk)
	}

	f.reset()
	chk = call(t, cs, "rex_hosts", map[string]any{"action": "check"})
	if r, _ := chk["reachable"].([]any); len(r) != 1 || len(chk["hosts"].([]any)) != 2 {
		t.Errorf("check all: %v", chk)
	}
	if msg := callErr(t, cs, "rex_hosts", map[string]any{"action": "remove"}); !strings.Contains(msg, "remove") {
		t.Errorf("bad action: %s", msg)
	}
}

func TestRemoteRoutingAndEnvironment(t *testing.T) {
	cs, f := located(t)

	cap := call(t, cs, "rex_capture", map[string]any{"server": fakeHostOK, "session": "session:r1", "block": "block:r1"})
	calls := f.calls()
	if len(calls) != 2 { // capture, then block call process
		t.Fatalf("calls: %+v", calls)
	}
	for _, c := range calls {
		if c.Server != fakeHostOK {
			t.Errorf("%q went to server %q", c.joined(), c.Server)
		}
		if !strings.Contains(c.joined(), "-s session:r1") || !strings.Contains(c.joined(), "-b block:r1") {
			t.Errorf("explicit IDs missing: %q", c.joined())
		}
		if _, ok := c.Env["REX_SESSION"]; ok {
			t.Errorf("remote rex saw REX_SESSION: %q", c.joined())
		}
		if _, ok := c.Env["REX_BLOCK"]; ok {
			t.Errorf("remote rex saw REX_BLOCK: %q", c.joined())
		}
	}
	if text := cap["text"].(string); !strings.Contains(text, "remote screen") || !strings.Contains(text, `"server":"studio"`) {
		t.Errorf("capture result: %v", cap)
	}
	if calls[0].joined() != "capture -s session:r1 -b block:r1 --trim --unwrap" {
		t.Errorf("capture argv: %q", calls[0].joined())
	}

	// A server address rather than a label routes the same way.
	f.reset()
	call(t, cs, "rex_inspect", map[string]any{"what": "sessions", "server": fakeHostOK})
	if c := f.one(); c.Server != fakeHostOK || c.joined() != "ls --json" {
		t.Errorf("inspect sessions: %+v", c)
	}
}

func TestRemoteNeverInheritsLocalIDs(t *testing.T) {
	cs, f := located(t)
	srv := fakeHostOK

	// Calls that need an ID fail before any rex command runs.
	cases := []struct {
		tool string
		args map[string]any
		want string
	}{
		{"rex_capture", map[string]any{"server": srv}, "session is required when server is set"},
		{"rex_capture", map[string]any{"server": srv, "session": "session:r1"}, "block is required when server is set"},
		{"rex_send", map[string]any{"server": srv, "text": "ls", "enter": true}, "session is required when server is set"},
		{"rex_send", map[string]any{"server": srv, "session": "session:r1", "text": "ls"}, "block is required when server is set"},
		{"rex_wait", map[string]any{"server": srv}, "target is required when server is set"},
		{"rex_wait", map[string]any{"server": srv, "target": "block:r1"}, "session is required when server is set"},
		{"rex_run", map[string]any{"server": srv, "command": []string{"ls"}}, "session is required when server is set"},
		{"rex_run", map[string]any{"server": srv, "session": "session:r1", "placement": "split"}, "anchor is required"},
		{"rex_layout", map[string]any{"server": srv, "action": "zoom"}, "session is required when server is set"},
		{"rex_layout", map[string]any{"server": srv, "session": "session:r1", "action": "zoom"}, "target is required when server is set"},
		{"rex_layout", map[string]any{"server": srv, "session": "session:r1", "action": "move", "direction": "right", "anchor": "block:r2"}, "target is required when server is set"},
		{"rex_session", map[string]any{"server": srv, "action": "rename", "label": "new-name"}, "session is required when server is set"},
		{"rex_session", map[string]any{"server": srv, "action": "move", "index": 1}, "session is required when server is set"},
		{"rex_inspect", map[string]any{"server": srv, "what": "session"}, "session is required when server is set"},
		{"rex_inspect", map[string]any{"server": srv, "what": "window"}, "session is required when server is set"},
		{"rex_inspect", map[string]any{"server": srv, "what": "block"}, "session is required when server is set"},
		{"rex_inspect", map[string]any{"server": srv, "session": "session:r1", "what": "block"}, "block is required when server is set"},
		{"rex_api", map[string]any{"server": srv, "op": "call", "method": "pwd", "block": "block:r1"}, "session is required when server is set"},
		{"rex_api", map[string]any{"server": srv, "op": "describe", "method": "pwd", "block": "block:r1"}, "session is required when server is set"},
		{"rex_events", map[string]any{"server": srv, "scope": "session"}, "needs a session when server is set"},
	}
	for _, tc := range cases {
		f.reset()
		msg := callErr(t, cs, tc.tool, tc.args)
		if !strings.Contains(msg, tc.want) {
			t.Errorf("%s %v: want %q in error, got %q", tc.tool, tc.args, tc.want, msg)
		}
		if !strings.Contains(msg, srv) {
			t.Errorf("%s %v: error should name the host: %q", tc.tool, tc.args, msg)
		}
		if calls := f.calls(); len(calls) != 0 {
			t.Errorf("%s %v: rex ran anyway: %+v", tc.tool, tc.args, calls)
		}
	}

	// The send tool's own-pane refusal is about the local pane only; on a
	// remote host the honest answer is that no pane is known.
	msg := callErr(t, cs, "rex_send", map[string]any{"server": srv, "session": "session:r1", "text": "x"})
	if strings.Contains(msg, "own pane") {
		t.Errorf("remote send gave the local own-pane refusal: %s", msg)
	}

	// inspect what=auto falls back to the session list, not to the local session.
	f.reset()
	call(t, cs, "rex_inspect", map[string]any{"server": srv})
	if c := f.one(); c.joined() != "ls --json" || c.Server != srv {
		t.Errorf("auto inspect: %+v", c)
	}

	// Explicit IDs on the remote host are passed through, and the local pane
	// is never marked as "you" there even when an ID coincides.
	f.reset()
	ins := call(t, cs, "rex_inspect", map[string]any{"server": srv, "what": "session", "session": "session:r1"})
	if c := f.one(); c.joined() != "session inspect session:r1 --json" {
		t.Errorf("session inspect: %+v", c)
	}
	b, _ := json.Marshal(ins["summary"])
	if strings.Contains(string(b), `"you":true`) {
		t.Errorf("remote pane marked as the caller's own: %s", b)
	}
	if ins["server"] != srv {
		t.Errorf("summary lacks server: %v", ins)
	}

	// Defaults do not leak into tools where a session is optional.
	f.reset()
	call(t, cs, "rex_api", map[string]any{"server": srv, "op": "call", "method": "server.status"})
	if c := f.one(); c.joined() != "api call server.status" {
		t.Errorf("api call: %q", c.joined())
	}
	f.reset()
	call(t, cs, "rex_do", map[string]any{"server": srv, "script": "return 1"})
	if c := f.one(); strings.Contains(c.joined(), "-s ") {
		t.Errorf("do leaked local session: %q", c.joined())
	}
	f.reset()
	call(t, cs, "rex_session", map[string]any{"server": srv, "action": "kill", "sessions": []string{"session:r9"}})
	if c := f.one(); c.joined() != "kill session:r9" || c.Server != srv {
		t.Errorf("kill: %+v", c)
	}

	// whoami describes the remote host without local defaults.
	f.reset()
	who := call(t, cs, "rex_whoami", map[string]any{"server": srv})
	if who["remote"] != true || who["warning"] != nil {
		t.Errorf("remote whoami: %v", who)
	}
	if d := who["tool_defaults"].(map[string]any); d["server"] != srv || d["session"] != nil || d["block"] != nil {
		t.Errorf("remote tool_defaults: %v", d)
	}

	// Events scopes carry the server and no local session.
	s := New(Config{Rex: &rexcli.Client{Bin: "/nonexistent"}, Session: "session:x"})
	sc, err := s.scopeFor(eventsIn{Scope: "server", Server: srv})
	if err != nil || sc.Server != srv || sc.Session != "" {
		t.Errorf("remote server scope: %+v %v", sc, err)
	}
	if _, err := s.scopeFor(eventsIn{Scope: "session", Server: srv}); err == nil {
		t.Error("remote session scope without session should fail")
	}
	sc, _ = s.scopeFor(eventsIn{Scope: "session"})
	if sc.Session != "session:x" || sc.Server != "" {
		t.Errorf("local session scope: %+v", sc)
	}
}

func TestLocalDefaultsUnchanged(t *testing.T) {
	cs, f := located(t)

	call(t, cs, "rex_capture", nil)
	calls := f.calls()
	if len(calls) != 2 || calls[0].joined() != "capture -s session:x -b block:me --trim --unwrap" {
		t.Fatalf("local capture: %+v", calls)
	}
	for _, c := range calls {
		if c.Server != "" {
			t.Errorf("local call got --server %q", c.Server)
		}
		if c.Env["REX_SESSION"] != "session:x" || c.Env["REX_BLOCK"] != "block:me" {
			t.Errorf("local rex lost its environment: %v", c.Env)
		}
	}

	// An explicit empty server is the default server.
	f.reset()
	call(t, cs, "rex_capture", map[string]any{"server": "  "})
	if c := f.calls()[0]; c.Server != "" || !strings.Contains(c.joined(), "-s session:x") {
		t.Errorf("blank server: %+v", c)
	}

	if msg := callErr(t, cs, "rex_send", map[string]any{"text": "ls", "enter": true}); !strings.Contains(msg, "own pane") {
		t.Errorf("own-pane refusal: %s", msg)
	}

	f.reset()
	call(t, cs, "rex_inspect", nil)
	if c := f.one(); c.joined() != "session inspect session:x --json" {
		t.Errorf("auto inspect: %q", c.joined())
	}
	f.reset()
	ins := call(t, cs, "rex_inspect", map[string]any{"what": "session"})
	b, _ := json.Marshal(ins["summary"])
	if !strings.Contains(string(b), `"you":true`) || ins["server"] != nil {
		t.Errorf("local summary: %s", b)
	}

	f.reset()
	call(t, cs, "rex_session", map[string]any{"action": "rename", "label": "fix-things"})
	if c := f.one(); c.joined() != "session rename session:x fix-things" {
		t.Errorf("rename: %q", c.joined())
	}

	f.reset()
	run := call(t, cs, "rex_run", map[string]any{"placement": "split", "command": []string{"top"}, "focus": false})
	if c := f.one(); c.joined() != "split -s session:x -b block:me --split=right --keep-open --focus=false --json -- top" {
		t.Errorf("split: %q", c.joined())
	}
	if run["server"] != nil || run["session"] != "session:x" || run["block_id"] != "block:lb2" {
		t.Errorf("split result: %v", run)
	}

	f.reset()
	w := call(t, cs, "rex_wait", map[string]any{"timeout": "1s"})
	if c := f.one(); c.joined() != "wait -s session:x block:me --for 1s --json" {
		t.Errorf("wait: %q", c.joined())
	}
	if w["server"] != nil || w["exit_code"] != float64(0) {
		t.Errorf("wait result: %v", w)
	}

	who := call(t, cs, "rex_whoami", nil)
	d := who["tool_defaults"].(map[string]any)
	if d["session"] != "session:x" || d["block"] != "block:me" || who["remote"] != nil {
		t.Errorf("local whoami: %v", who)
	}
}

func TestRemoteConnectionErrors(t *testing.T) {
	cs, f := located(t)

	msg := callErr(t, cs, "rex_capture", map[string]any{"server": "nosuch", "session": "session:r1", "block": "block:r1"})
	for _, want := range []string{"connecting to Rex server", `"nosuch" is not a saved host label`, "saved: laptop, studio", "rex_hosts"} {
		if !strings.Contains(msg, want) {
			t.Errorf("unknown label error lacks %q: %s", want, msg)
		}
	}
	// The failed call ran rex once; the hint read the hosts list once.
	calls := f.calls()
	if len(calls) != 2 || calls[0].Server != "nosuch" || calls[1].joined() != "hosts --json" {
		t.Errorf("calls: %+v", calls)
	}

	f.reset()
	msg = callErr(t, cs, "rex_session", map[string]any{"server": fakeHostDown, "action": "create", "label": "x"})
	if !strings.Contains(msg, `"laptop" is a saved host but did not answer`) || !strings.Contains(msg, "action=check") {
		t.Errorf("down host error: %s", msg)
	}
	// Labels are cached, so no second hosts read.
	if calls := f.calls(); len(calls) != 1 {
		t.Errorf("hosts list re-read: %+v", calls)
	}

	// Local failures carry no hosts hint.
	f.reset()
	msg = callErr(t, cs, "rex_session", map[string]any{"action": "kill"})
	if strings.Contains(msg, "saved host") {
		t.Errorf("local error got a hosts hint: %s", msg)
	}
}

func TestRemoteWorkflow(t *testing.T) {
	cs, f := located(t)
	srv := fakeHostOK

	created := call(t, cs, "rex_session", map[string]any{"server": srv, "action": "create", "label": "remote-build", "cwd": "/srv/app"})
	c := f.one()
	if c.Server != srv || c.joined() != "new remote-build -c /srv/app --json" {
		t.Errorf("create: %+v", c)
	}
	sid, _ := created["session_id"].(string)
	bid, _ := created["block_id"].(string)
	if sid != "session:rnew" || bid != "block:rb1" || created["server"] != srv {
		t.Errorf("create result: %v", created)
	}
	if hint, _ := created["hint"].(string); !strings.Contains(hint, "server="+srv) || !strings.Contains(hint, "path there") {
		t.Errorf("create hint: %q", hint)
	}

	f.reset()
	split := call(t, cs, "rex_run", map[string]any{"server": srv, "session": sid, "placement": "split", "anchor": bid, "direction": "below", "ratio": 30, "label": "monitor", "command": []string{"top"}, "focus": false})
	if c := f.one(); c.Server != srv || c.joined() != "split -s session:rnew -b block:rb1 --split=below --ratio 30 --keep-open --label monitor --focus=false --json -- top" {
		t.Errorf("split: %+v", c)
	}
	if split["server"] != srv || split["block_id"] != "block:rb2" {
		t.Errorf("split result: %v", split)
	}

	f.reset()
	cap := call(t, cs, "rex_capture", map[string]any{"server": srv, "session": sid, "block": split["block_id"]})
	if text := cap["text"].(string); !strings.Contains(text, "remote screen") || !strings.Contains(text, `"server":"`+srv+`"`) {
		t.Errorf("capture: %v", cap)
	}
	for _, c := range f.calls() {
		if c.Server != srv || len(c.Env) != 0 {
			t.Errorf("capture call: %+v", c)
		}
	}

	f.reset()
	killed := call(t, cs, "rex_session", map[string]any{"server": srv, "action": "kill", "sessions": []string{sid}})
	if c := f.one(); c.Server != srv || c.joined() != "kill session:rnew" {
		t.Errorf("kill: %+v", c)
	}
	if killed["server"] != srv {
		t.Errorf("kill result: %v", killed)
	}
}

func TestCodeModeRemote(t *testing.T) {
	cs, f := located(t)
	st, text, isErr := codeCall(t, cs, `
		const hosts = await rex.hosts({});
		const s = await rex.session({action: "create", label: "mcp-code", cwd: "/srv"});
		const c = await rex.capture({session: s.session_id, block: s.block_id, include_process: false});
		let missing = "";
		try { await rex.capture({}); } catch (e) { missing = e.message; }
		const here = await rex.whoami({server: ""});
		return {labels: hosts.hosts.map(h => h.label), server: s.server, screen: c.screen, missing, hereRemote: here.remote === true};`,
		map[string]any{"server": fakeHostOK})
	if isErr {
		t.Fatalf("script failed: %s", text)
	}
	var out struct {
		Labels     []string `json:"labels"`
		Server     string   `json:"server"`
		Screen     string   `json:"screen"`
		Missing    string   `json:"missing"`
		HereRemote bool     `json:"hereRemote"`
	}
	b, _ := json.Marshal(st["result"])
	_ = json.Unmarshal(b, &out)
	if len(out.Labels) != 2 || out.Server != fakeHostOK || !strings.Contains(out.Screen, "remote screen") || out.HereRemote {
		t.Errorf("result: %s", b)
	}
	if !strings.Contains(out.Missing, "session is required when server is set") {
		t.Errorf("missing-ID error inside script: %q", out.Missing)
	}
	byCmd := map[string]fakeCall{}
	for _, c := range f.calls() {
		byCmd[c.Args[0]] = c
	}
	if byCmd["hosts"].Server != "" || byCmd["new"].Server != fakeHostOK || byCmd["capture"].Server != fakeHostOK || byCmd["whoami"].Server != "" {
		t.Errorf("routing: %+v", byCmd)
	}
	if _, ok := byCmd["new"].Env["REX_SESSION"]; ok {
		t.Error("remote call from script saw REX_SESSION")
	}
}

// TestConfiguredRemoteServer covers -server at startup: the default client
// talks to another host, so its rex processes must not see the local pane's
// variables, while explicit -session/-block flags still act as defaults.
func TestConfiguredRemoteServer(t *testing.T) {
	cli, f := newFake(t)
	cli.Server = fakeHostOK
	cs := connect(t, Config{Rex: cli, Session: "session:r", Block: "block:r"})

	call(t, cs, "rex_capture", map[string]any{"include_process": false})
	c := f.one()
	if c.Server != fakeHostOK || c.joined() != "capture -s session:r -b block:r --trim --unwrap" {
		t.Errorf("configured defaults: %+v", c)
	}
	if len(c.Env) != 0 {
		t.Errorf("default client leaked local variables to %s: %v", fakeHostOK, c.Env)
	}

	// Naming the configured host explicitly is the same, local-to-it call.
	f.reset()
	call(t, cs, "rex_capture", map[string]any{"server": fakeHostOK, "include_process": false})
	if c := f.one(); c.joined() != "capture -s session:r -b block:r --trim --unwrap" || len(c.Env) != 0 {
		t.Errorf("explicit configured host: %+v", c)
	}
	who := call(t, cs, "rex_whoami", nil)
	if d := who["tool_defaults"].(map[string]any); d["server"] != fakeHostOK || d["session"] != "session:r" || who["remote"] != nil {
		t.Errorf("whoami: %v", who)
	}

	// A third host gets neither the flags nor the environment.
	f.reset()
	if msg := callErr(t, cs, "rex_capture", map[string]any{"server": "attic", "session": "session:a", "block": "block:a"}); !strings.Contains(msg, `"attic" is not a saved host`) {
		t.Errorf("third host: %s", msg)
	}
	if c := f.calls()[0]; c.Server != "attic" || len(c.Env) != 0 {
		t.Errorf("third host call: %+v", c)
	}

	// Without flags there is no default at all, and still no environment.
	cli2, f2 := newFake(t)
	cli2.Server = fakeHostOK
	cs2 := connect(t, Config{Rex: cli2})
	call(t, cs2, "rex_inspect", nil)
	if c := f2.one(); c.joined() != "ls --json" || c.Server != fakeHostOK || len(c.Env) != 0 {
		t.Errorf("no-flag startup: %+v", c)
	}
	if !strings.Contains(cs2.InitializeResult().Instructions, "no default location") {
		t.Error("instructions should say there is no default location")
	}
}
