package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestUnwrapResult(t *testing.T) {
	v, err := unwrapResult(jsonResult(map[string]any{"a": 1}), nil)
	if err != nil || string(v) != `{"a":1}` {
		t.Errorf("structured: %s %v", v, err)
	}
	v, _ = unwrapResult(textResult(`{"b":2}`, nil), nil)
	if string(v) != `{"b":2}` {
		t.Errorf("json text: %s", v)
	}
	v, _ = unwrapResult(textResult("plain words", nil), nil)
	if string(v) != `"plain words"` {
		t.Errorf("plain text: %s", v)
	}
	r := textResult("bad thing", nil)
	r.IsError = true
	if _, err := unwrapResult(r, nil); err == nil || err.Error() != "bad thing" {
		t.Errorf("isError: %v", err)
	}
}

func TestCodeToolRegistryOffline(t *testing.T) {
	s := New(Config{Version: "test"})
	if len(s.tools) != 12 {
		t.Fatalf("registry has %d tools", len(s.tools))
	}
	if s.findTool("capture") == nil || s.findTool("rex_capture") == nil || s.findTool("rex.capture") == nil {
		t.Error("findTool")
	}
	// Argument validation happens before the handler runs.
	_, err := s.findTool("inspect").call(context.Background(), json.RawMessage(`{"what":"nonsense"}`))
	if err == nil || !strings.Contains(err.Error(), "invalid arguments") {
		t.Errorf("want validation error, got %v", err)
	}
	only := New(Config{Version: "test", CodeMode: CodeModeOnly})
	if len(only.tools) != 12 {
		t.Errorf("only mode registry: %d", len(only.tools))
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
		const [found, tool, method, ns] = await Promise.all([
			search("split a pane", {limit: 5}),
			describe("rex.capture"),
			describe("api.session.view"),
			describe("rex"),
		]);
		console.log("found", found.results.map(r => r.path).join(","));
		return {
			paths: found.results.map(r => r.path),
			toolTypes: tool.types,
			methodTypes: method.types,
			methodCall: method.call,
			nsHasRun: ns.types.includes("run(args:"),
			blockPwd: (await describe("block.pwd")).kind,
		};`, nil)
	if isErr {
		t.Fatalf("discovery script failed: %s", text)
	}
	var out struct {
		Paths       []string `json:"paths"`
		ToolTypes   string   `json:"toolTypes"`
		MethodTypes string   `json:"methodTypes"`
		MethodCall  string   `json:"methodCall"`
		NsHasRun    bool     `json:"nsHasRun"`
		BlockPwd    string   `json:"blockPwd"`
	}
	b, _ := json.Marshal(st["result"])
	_ = json.Unmarshal(b, &out)
	if !strings.Contains(strings.Join(out.Paths, " "), "api.session.new_split") && !strings.Contains(strings.Join(out.Paths, " "), "rex.run") {
		t.Errorf("search did not find a split tool: %v", out.Paths)
	}
	if !strings.Contains(out.ToolTypes, "capture(args: {") || !strings.Contains(out.ToolTypes, "block?: string;") {
		t.Errorf("tool types: %s", out.ToolTypes)
	}
	if !strings.Contains(out.MethodTypes, "type Args = {") || !strings.Contains(out.MethodCall, `rex.api({op: "call", method: "session.view"`) {
		t.Errorf("method describe: %s / %s", out.MethodTypes, out.MethodCall)
	}
	if !out.NsHasRun || out.BlockPwd != "block_method" {
		t.Errorf("namespace/block describe: %+v", out)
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
	_, text, isErr = codeCall(t, cs, `for(;;){}`, map[string]any{"timeout": "1s"})
	if !isErr || !strings.Contains(text, "timed out") {
		t.Errorf("timeout: %s", text)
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
