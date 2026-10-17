package server

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thehumanworks/rex-mcp-server/internal/rexcli"
)

// The deterministic tests run this test binary as a fake rex: TestMain
// notices the marker variable and answers like the CLI would, recording
// every invocation (arguments, --server, and the REX_* variables it saw) in
// a file the test reads back. No Rex server is involved.

const (
	fakeMarker = "REX_MCP_FAKE_REX"
	fakeDir    = "REX_MCP_FAKE_DIR"

	fakeHostOK   = "studio" // saved and reachable
	fakeHostDown = "laptop" // saved, not reachable from here
)

func TestMain(m *testing.M) {
	if os.Getenv(fakeMarker) == "1" {
		os.Exit(fakeRexMain(os.Args[1:]))
	}
	os.Exit(m.Run())
}

// fakeCall is one recorded rex invocation.
type fakeCall struct {
	Args   []string          `json:"args"`   // after the global flags
	Server string            `json:"server"` // the --server value
	Env    map[string]string `json:"env"`    // REX_SESSION and REX_BLOCK as seen
}

func (c fakeCall) joined() string { return strings.Join(c.Args, " ") }

type fakeRex struct {
	t   *testing.T
	dir string
}

// newFake returns a client that runs the fake, carrying REX_SESSION and
// REX_BLOCK in its environment the way an inherited pane would.
func newFake(t *testing.T) (*rexcli.Client, *fakeRex) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeRex{t: t, dir: t.TempDir()}
	cli := &rexcli.Client{Bin: exe, Env: []string{fakeMarker + "=1", fakeDir + "=" + f.dir, "REX_SESSION=session:x", "REX_BLOCK=block:me"}}
	return cli, f
}

func (f *fakeRex) calls() []fakeCall {
	f.t.Helper()
	fh, err := os.Open(filepath.Join(f.dir, "calls.jsonl"))
	if err != nil {
		return nil
	}
	defer fh.Close()
	var out []fakeCall
	sc := bufio.NewScanner(fh)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var c fakeCall
		if err := json.Unmarshal(sc.Bytes(), &c); err != nil {
			f.t.Fatalf("bad call record %q: %v", sc.Text(), err)
		}
		out = append(out, c)
	}
	return out
}

func (f *fakeRex) reset() { _ = os.Remove(filepath.Join(f.dir, "calls.jsonl")) }

// one returns the single recorded call, failing when there is not exactly one.
func (f *fakeRex) one() fakeCall {
	f.t.Helper()
	calls := f.calls()
	if len(calls) != 1 {
		f.t.Fatalf("want exactly 1 rex call, got %d: %+v", len(calls), calls)
	}
	return calls[0]
}

// fakeRexMain is the fake's entry point. It returns the exit code.
func fakeRexMain(argv []string) int {
	var server string
	var args []string
	for i := 0; i < len(argv); i++ {
		a := argv[i]
		switch {
		case a == "--color=never":
		case a == "--server" && i+1 < len(argv):
			server = argv[i+1]
			i++
		case a == "--timeout" && i+1 < len(argv):
			i++
		default:
			args = append(args, a)
		}
	}
	rec := fakeCall{Args: args, Server: server, Env: map[string]string{}}
	for _, k := range []string{"REX_SESSION", "REX_BLOCK"} {
		if v, ok := os.LookupEnv(k); ok {
			rec.Env[k] = v
		}
	}
	if dir := os.Getenv(fakeDir); dir != "" {
		if fh, err := os.OpenFile(filepath.Join(dir, "calls.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
			b, _ := json.Marshal(rec)
			fmt.Fprintln(fh, string(b))
			fh.Close()
		}
	}
	if len(args) == 0 {
		return 0
	}
	hasJSON := false
	for _, a := range args {
		if a == "--json" {
			hasJSON = true
		}
	}

	// The hosts commands never depend on --server: the list is the user's.
	if args[0] == "hosts" {
		if len(args) > 1 && args[1] == "check" {
			var want []string
			for _, a := range args[2:] {
				if !strings.HasPrefix(a, "--") {
					want = append(want, strings.ToLower(a))
				}
			}
			all := []map[string]any{
				{"label": fakeHostOK, "id": "host:1", "status": "reachable", "endpoint": "https://studio.ts.net", "attempts": []any{map[string]any{"endpoint": "https://studio.ts.net"}}},
				{"label": fakeHostDown, "id": "host:2", "status": "not reachable from here", "endpoint": "", "detail": "dial tcp: i/o timeout"},
			}
			var hosts []map[string]any
			for _, h := range all {
				if len(want) == 0 {
					hosts = append(hosts, h)
					continue
				}
				for _, w := range want {
					if w == h["label"] {
						hosts = append(hosts, h)
					}
				}
			}
			return emit(map[string]any{"hosts": hosts})
		}
		return emit(map[string]any{
			"home": map[string]any{"label": "", "endpoint": "unix:///local.sock", "this_machine": true, "reached": true},
			"hosts": []any{
				map[string]any{"host": map[string]any{"id": "host:2", "label": fakeHostDown, "endpoints": []string{"laptop.ts.net"}, "source": "init.lua:4"}, "from": "this machine", "held": false},
				map[string]any{"host": map[string]any{"id": "host:1", "label": fakeHostOK, "endpoints": []string{"https://studio.ts.net", "192.168.1.20:7297"}, "added_from": "thestudio", "updated_at": "2026-10-17T11:44:51Z"}, "from": "home", "held": false},
			},
			"warnings": []string{},
		})
	}

	// Connection outcome per server.
	switch server {
	case "", fakeHostOK:
	case fakeHostDown:
		fmt.Fprintf(os.Stderr, "Error: connecting to Rex server: probing https://laptop.ts.net: connecting to API control: dial tcp: i/o timeout\n")
		return 4
	default:
		fmt.Fprintf(os.Stderr, "Error: connecting to Rex server: probing https://%s: connecting to API control: failed to WebSocket dial: dial tcp: lookup %s: no such host\n", server, server)
		return 4
	}
	p := "l" // ID prefix: local
	if server != "" {
		p = "r"
	}
	id := func(kind, n string) string { return kind + ":" + p + n }

	cmd := args[0]
	sub := ""
	if len(args) > 1 {
		sub = args[1]
	}
	switch {
	case cmd == "whoami":
		out := map[string]any{"account": "t", "endpoint": "unix:///local.sock"}
		if server != "" {
			out["endpoint"] = "https://studio.ts.net"
		} else if sid, ok := os.LookupEnv("REX_SESSION"); ok {
			out["session_id"] = sid
			out["block_id"] = os.Getenv("REX_BLOCK")
		}
		return emit(out)
	case cmd == "ls":
		return emit(map[string]any{"sessions": []any{map[string]any{"session_id": id("session", "1"), "label": "one"}}})
	case cmd == "new":
		return emit(map[string]any{"session_id": id("session", "new"), "initial_windows": []any{map[string]any{"window_id": id("window", "w1"), "block_ids": []string{id("block", "b1")}}}})
	case cmd == "run" || cmd == "split" || (cmd == "window" && sub == "new"):
		return emit(map[string]any{"window_id": id("window", "w2"), "block_ids": []string{id("block", "b2")}, "revision": 2})
	case cmd == "session" && sub == "inspect":
		sid := "session:x"
		for _, a := range args[2:] {
			if !strings.HasPrefix(a, "-") {
				sid = a
			}
		}
		return emit(map[string]any{"revision": 1, "session_id": sid, "label": "one", "active_window_id": "window:w1", "windows": []any{map[string]any{
			"window_id": "window:w1", "label": "main", "focused_block_id": "block:me",
			"layers": []any{map[string]any{"layer_id": "l", "kind": "tiled", "blocks": []any{map[string]any{"block_id": "block:me", "label": "shell", "flavor": "com.superlogical.terminal"}}}},
		}}})
	case cmd == "capture":
		fmt.Printf("%s screen\n", map[string]string{"l": "local", "r": "remote"}[p])
		return 0
	case cmd == "block" && sub == "call":
		return emit(map[string]any{"foreground": map[string]any{"name": "zsh", "cwd": "/srv", "pid": 1}})
	case cmd == "block" && sub == "inspect":
		return emit(map[string]any{"session_id": "session:x", "block": map[string]any{"block_id": "block:b1"}, "api": map[string]any{"methods": map[string]any{"pwd": map[string]any{"description": "d"}}, "events": map[string]any{}}})
	case cmd == "wait":
		return emit(map[string]any{"exit_code": 0})
	case cmd == "api" && sub == "list":
		return emit(map[string]any{"methods": []any{map[string]any{"name": "session.view", "description": "View a session."}}, "block_types": []any{}})
	case cmd == "skill":
		fmt.Println("guide")
		return 0
	}
	if hasJSON {
		return emit(map[string]any{})
	}
	return 0
}

func emit(v any) int {
	b, _ := json.Marshal(v)
	fmt.Println(string(b))
	return 0
}
