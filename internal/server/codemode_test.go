package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestCodeToolRegistryOffline(t *testing.T) {
	s := New(Config{Version: "test"})
	if n := len(s.code.Tools()); n != 13 {
		t.Fatalf("registry has %d tools", n)
	}
	// Scripts reach tools by member name, full name, or namespace path, and
	// argument validation happens before the handler runs.
	for _, name := range []string{"inspect", "rex_inspect", "rex.inspect"} {
		_, err := s.code.Call(context.Background(), name, json.RawMessage(`{"what":"nonsense"}`))
		if err == nil || !strings.Contains(err.Error(), "invalid arguments") {
			t.Errorf("%s: want validation error, got %v", name, err)
		}
	}
	if !strings.Contains(s.code.Declarations(), "declare const rex: {") {
		t.Error("declarations")
	}
	if got := string(withDefaultServer(json.RawMessage(`{"block":"b"}`), "lab")); got != `{"block":"b","server":"lab"}` {
		t.Errorf("withDefaultServer: %s", got)
	}
	if got := string(withDefaultServer(json.RawMessage(`{"server":"own"}`), "lab")); got != `{"server":"own"}` {
		t.Errorf("withDefaultServer keeps explicit: %s", got)
	}

	only := New(Config{Version: "test", CodeMode: CodeModeOnly})
	if n := len(only.code.Tools()); n != 13 {
		t.Errorf("only mode registry: %d", n)
	}
	if !strings.Contains(only.instructions(), "Everything happens through `rex_code`") {
		t.Error("only-mode instructions")
	}
	off := New(Config{Version: "test", CodeMode: CodeModeOff})
	if strings.Contains(off.instructions(), "rex_code") {
		t.Error("off-mode instructions mention rex_code")
	}
}

func codeCall(t *testing.T, cs *mcp.ClientSession, code string, args map[string]any) (map[string]any, string, bool) {
	t.Helper()
	if args == nil {
		args = map[string]any{}
	}
	args["code"] = code
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "rex_code", Arguments: args})
	if err != nil {
		t.Fatalf("rex_code: %v", err)
	}
	text := res.Content[0].(*mcp.TextContent).Text
	var structured map[string]any
	b, _ := json.Marshal(res.StructuredContent)
	_ = json.Unmarshal(b, &structured)
	return structured, text, res.IsError
}

func TestLiveCodeMode(t *testing.T) {
	cs, _ := live(t)

	// Discovery from inside the sandbox.
	st, text, isErr := codeCall(t, cs, `
		const [found, tool, byName, method, ns] = await Promise.all([
			search("split a pane", {limit: 5}),
			describe("rex.capture"),
			describe("rex_capture"),
			describe("api.session.view"),
			describe("rex"),
		]);
		console.log("found", found.results.map(r => r.path).join(","));
		return {
			paths: found.results.map(r => r.path),
			toolTypes: tool.types,
			sameByName: byName.path === tool.path,
			methodTypes: method.types,
			methodCall: method.call,
			nsHasRun: ns.types.includes("run(args:"),
			blockPwd: (await describe("block.pwd")).kind,
			apiGroup: (await describe("api")).members.length,
		};`, nil)
	if isErr {
		t.Fatalf("discovery script failed: %s", text)
	}
	var out struct {
		Paths       []string `json:"paths"`
		ToolTypes   string   `json:"toolTypes"`
		SameByName  bool     `json:"sameByName"`
		MethodTypes string   `json:"methodTypes"`
		MethodCall  string   `json:"methodCall"`
		NsHasRun    bool     `json:"nsHasRun"`
		BlockPwd    string   `json:"blockPwd"`
		APIGroup    int      `json:"apiGroup"`
	}
	b, _ := json.Marshal(st["result"])
	_ = json.Unmarshal(b, &out)
	if !strings.Contains(strings.Join(out.Paths, " "), "api.session.new_split") && !strings.Contains(strings.Join(out.Paths, " "), "rex.run") {
		t.Errorf("search did not find a split tool: %v", out.Paths)
	}
	if !strings.Contains(out.ToolTypes, "capture(args: {") || !strings.Contains(out.ToolTypes, "block?: string;") || !out.SameByName {
		t.Errorf("tool types: %s", out.ToolTypes)
	}
	if !strings.Contains(out.MethodTypes, "type Args = {") || !strings.Contains(out.MethodCall, `rex.api({op: "call", method: "session.view"`) {
		t.Errorf("method describe: %s / %s", out.MethodTypes, out.MethodCall)
	}
	if !out.NsHasRun || out.BlockPwd != "block_method" || out.APIGroup < 10 {
		t.Errorf("namespace/block/group describe: %+v", out)
	}
	if !strings.Contains(text, "Script completed") || !strings.Contains(text, "<console_output>\nfound ") {
		t.Errorf("text report: %s", text)
	}

	// A real workflow in a scratch session: create, run with wait, capture
	// two panes in parallel, summarise, and clean up.
	label := "mcp-code-" + t.Name()
	st, text, isErr = codeCall(t, cs, `
		const s = await rex.session({action: "create", label: `+"`"+label+"`"+`, cwd: "/tmp"});
		try {
			const r = await rex.run({session: s.session_id, placement: "tab", command: ["sh", "-c", "echo code-mode-ok; exit 7"], wait: "20s", focus: false});
			const [shell, ran] = await Promise.all([
				rex.capture({session: s.session_id, block: s.block_id}),
				rex.capture({session: s.session_id, block: r.block_id}),
			]);
			const info = await rex.inspect({session: s.session_id, what: "session"});
			return {exit: r.exit_code, sawOutput: ran.screen.includes("code-mode-ok"), windows: info.summary.windows.length, shellHasScreen: typeof shell.screen === "string"};
		} finally {
			await rex.session({action: "kill", sessions: [s.session_id]});
		}`, map[string]any{"timeout": "2m"})
	if isErr {
		t.Fatalf("workflow script failed: %s", text)
	}
	b, _ = json.Marshal(st["result"])
	var wf struct {
		Exit           float64 `json:"exit"`
		SawOutput      bool    `json:"sawOutput"`
		Windows        int     `json:"windows"`
		ShellHasScreen bool    `json:"shellHasScreen"`
	}
	_ = json.Unmarshal(b, &wf)
	if wf.Exit != 7 || !wf.SawOutput || wf.Windows != 2 || !wf.ShellHasScreen {
		t.Errorf("workflow result: %s", b)
	}
	if calls, _ := st["calls"].(float64); calls != 6 {
		t.Errorf("calls=%v", st["calls"])
	}

	// Failures are reported with console output, and tool errors are catchable.
	_, text, isErr = codeCall(t, cs, `console.log("step 1"); await rex.inspect({what: "nope"});`, nil)
	if !isErr || !strings.Contains(text, "Script failed") || !strings.Contains(text, "invalid arguments") || !strings.Contains(text, "step 1") {
		t.Errorf("failure report: %s", text)
	}
	st, text, isErr = codeCall(t, cs, `try { await rex.capture({session: "session:does-not-exist"}); return "no error"; } catch (e) { return {caught: e.message}; }`, nil)
	if isErr || !strings.Contains(text, "caught") {
		t.Errorf("catchable tool error: %s", text)
	}
	_, text, isErr = codeCall(t, cs, `await rex.captur({})`, nil)
	if !isErr || !strings.Contains(text, "Did you mean rex.capture") {
		t.Errorf("did-you-mean: %s", text)
	}
	_, text, isErr = codeCall(t, cs, `console.log("spinning"); for(;;){}`, map[string]any{"timeout": "1s"})
	if !isErr || !strings.Contains(text, "timed out") || !strings.Contains(text, "spinning") {
		t.Errorf("timeout keeps console output: %s", text)
	}

	// The declarations resource.
	rr, err := cs.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: "rex://code/types"})
	if err != nil || !strings.Contains(rr.Contents[0].Text, "declare const rex: {") || !strings.Contains(rr.Contents[0].Text, "declare function search(") {
		t.Errorf("types resource: %v", err)
	}
}

func TestLiveCodeModeOnly(t *testing.T) {
	cs, _ := liveWith(t, Config{CodeMode: CodeModeOnly})
	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(tools.Tools) != 1 || tools.Tools[0].Name != "rex_code" {
		t.Fatalf("only mode exposes %d tools", len(tools.Tools))
	}
	st, text, isErr := codeCall(t, cs, `const w = await rex.whoami({}); return Object.keys(w);`, nil)
	if isErr || !strings.Contains(text, "whoami") {
		t.Errorf("whoami via script: %s %v", text, st)
	}
}
