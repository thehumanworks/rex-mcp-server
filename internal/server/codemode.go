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

	"github.com/thehumanworks/rex-mcp-server/internal/codemode"
)

// Code mode: one tool, rex_code, runs a JavaScript program in a sandbox. The
// program calls the other tools as rex.<name>(args) and discovers them with
// search() and describe(), the pattern Cloudflare's codemode package and
// pi's codemode extension established. Modes: "on" exposes rex_code beside
// the tools, "only" exposes just rex_code, "off" disables it.

const (
	CodeModeOn   = "on"
	CodeModeOnly = "only"
	CodeModeOff  = "off"

	codeNamespace     = "rex"
	codeMaxResult     = 24 << 10 // characters of result JSON shown to the model
	codeMaxLogs       = 16 << 10
	codeDefaultWait   = 60 * time.Second
	codeMaxWait       = 10 * time.Minute
	codeCatalogTTL    = 10 * time.Minute
	codeSearchDefault = 8
	codeSearchMax     = 25
)

// ValidCodeMode reports whether mode is a known code mode setting.
func ValidCodeMode(mode string) bool {
	return mode == CodeModeOn || mode == CodeModeOnly || mode == CodeModeOff
}

// toolEntry is a registered tool, callable in-process from scripts.
type toolEntry struct {
	tool   *mcp.Tool
	short  string // identifier used in scripts: rex_capture -> capture
	schema *jsonschema.Resolved
	call   func(ctx context.Context, args json.RawMessage) (*mcp.CallToolResult, error)
}

// addTool registers a tool with the MCP server (unless code mode is "only")
// and records it for code mode. Every tool goes through here.
func addTool[In any](s *Server, t *mcp.Tool, h mcp.ToolHandlerFor[In, any]) {
	if t.InputSchema == nil {
		t.InputSchema = schemaFor[In](nil)
	}
	var resolved *jsonschema.Resolved
	if sc, ok := t.InputSchema.(*jsonschema.Schema); ok {
		r, err := sc.Resolve(nil)
		if err != nil {
			panic(fmt.Sprintf("tool %s: resolve schema: %v", t.Name, err))
		}
		resolved = r
	}
	entry := &toolEntry{
		tool:   t,
		short:  codemode.Identifier(strings.TrimPrefix(t.Name, "rex_")),
		schema: resolved,
		call: func(ctx context.Context, args json.RawMessage) (*mcp.CallToolResult, error) {
			if len(args) == 0 || string(args) == "null" || string(args) == "undefined" {
				args = json.RawMessage("{}")
			}
			if resolved != nil {
				var inst any
				if err := json.Unmarshal(args, &inst); err != nil {
					return nil, fmt.Errorf("arguments must be a JSON object: %w", err)
				}
				if err := resolved.Validate(inst); err != nil {
					return nil, fmt.Errorf("invalid arguments: %v", err)
				}
			}
			var in In
			if err := json.Unmarshal(args, &in); err != nil {
				return nil, fmt.Errorf("invalid arguments: %w", err)
			}
			req := &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{Name: t.Name, Arguments: args}}
			res, _, err := h(ctx, req, in)
			return res, err
		},
	}
	s.tools = append(s.tools, entry)
	if s.cfg.CodeMode != CodeModeOnly {
		mcp.AddTool(s.mcp, t, h)
	}
}

func (s *Server) findTool(name string) *toolEntry {
	name = strings.TrimPrefix(name, codeNamespace+".")
	for _, t := range s.tools {
		if t.tool.Name == name || t.short == name {
			return t
		}
	}
	return nil
}

// unwrapResult turns a tool result into the value a script receives, the
// way Cloudflare's codemode does: errors reject, structured content wins,
// a single text that parses as JSON becomes that value, else the text.
func unwrapResult(res *mcp.CallToolResult, err error) (json.RawMessage, error) {
	if err != nil {
		return nil, err
	}
	if res == nil {
		return json.RawMessage("null"), nil
	}
	texts := make([]string, 0, len(res.Content))
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			texts = append(texts, tc.Text)
		}
	}
	if res.IsError {
		msg := strings.Join(texts, "\n")
		if msg == "" {
			msg = "tool failed"
		}
		return nil, errors.New(msg)
	}
	if res.StructuredContent != nil {
		return json.Marshal(res.StructuredContent)
	}
	if len(texts) == 1 {
		t := strings.TrimSpace(texts[0])
		if json.Valid([]byte(t)) && (strings.HasPrefix(t, "{") || strings.HasPrefix(t, "[")) {
			return json.RawMessage(t), nil
		}
		return json.Marshal(texts[0])
	}
	return json.Marshal(texts)
}

// ------------------------------------------------------------- catalogue

type catalogEntry struct {
	Path        string
	Kind        string // tool, api_method, block_method
	Description string
	Input       any // JSON Schema
	Output      any
	Extra       map[string]any // examples, validation notes, call hint
}

type catalog struct {
	entries []catalogEntry
	byPath  map[string]*catalogEntry
	index   *codemode.Index
	built   time.Time
	apiErr  string
}

// catalogFor returns the discovery catalogue: the registered tools plus the
// server API methods and block methods from rex api list, cached briefly.
func (s *Server) catalogFor(ctx context.Context, server string) *catalog {
	s.catMu.Lock()
	defer s.catMu.Unlock()
	key := server
	if c, ok := s.cats[key]; ok && time.Since(c.built) < codeCatalogTTL {
		return c
	}
	c := &catalog{byPath: map[string]*catalogEntry{}, built: time.Now()}
	for _, t := range s.tools {
		in := schemaToMap(t.tool.InputSchema)
		c.entries = append(c.entries, catalogEntry{
			Path:        codeNamespace + "." + t.short,
			Kind:        "tool",
			Description: strings.TrimSpace(t.tool.Title + ". " + t.tool.Description),
			Input:       in,
		})
	}
	var doc struct {
		Methods []struct {
			Name            string `json:"name"`
			Description     string `json:"description"`
			InputSchema     any    `json:"input_schema"`
			OutputSchema    any    `json:"output_schema"`
			RequestExample  any    `json:"request_example"`
			ResponseExample any    `json:"response_example"`
			ValidationNotes any    `json:"validation_notes"`
		} `json:"methods"`
		BlockTypes []struct {
			Creator string `json:"creator"`
			Methods []struct {
				Name            string `json:"name"`
				Description     string `json:"description"`
				ArgsSchema      any    `json:"args_schema"`
				OutputSchema    any    `json:"output_schema"`
				ValidationNotes any    `json:"validation_notes"`
			} `json:"methods"`
		} `json:"block_types"`
	}
	lctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := s.cli(server).RunJSON(lctx, &doc, "api", "list", "--json"); err != nil {
		c.apiErr = toolErr(err).Error()
		c.built = time.Time{} // retry next time
	}
	for _, m := range doc.Methods {
		extra := map[string]any{"call": fmt.Sprintf("await %s.api({op: \"call\", method: %q, args: {...}})", codeNamespace, m.Name)}
		if m.RequestExample != nil {
			extra["request_example"] = m.RequestExample
		}
		if m.ResponseExample != nil {
			extra["response_example"] = m.ResponseExample
		}
		if m.ValidationNotes != nil {
			extra["validation_notes"] = m.ValidationNotes
		}
		c.entries = append(c.entries, catalogEntry{Path: "api." + m.Name, Kind: "api_method", Description: m.Description, Input: m.InputSchema, Output: m.OutputSchema, Extra: extra})
	}
	for _, bt := range doc.BlockTypes {
		for _, m := range bt.Methods {
			path := "block." + m.Name
			if prev, ok := c.byPath[path]; ok {
				prev.Description += " Also provided by " + bt.Creator + "."
				continue
			}
			extra := map[string]any{
				"block_type": bt.Creator,
				"call":       fmt.Sprintf("await %s.api({op: \"call\", block: \"<pane id>\", method: %q, args: {...}})", codeNamespace, m.Name),
			}
			if m.ValidationNotes != nil {
				extra["validation_notes"] = m.ValidationNotes
			}
			e := catalogEntry{Path: path, Kind: "block_method", Description: fmt.Sprintf("%s (block method of %s panes)", m.Description, bt.Creator), Input: m.ArgsSchema, Output: m.OutputSchema, Extra: extra}
			c.entries = append(c.entries, e)
			c.byPath[path] = &c.entries[len(c.entries)-1]
		}
	}
	c.byPath = map[string]*catalogEntry{}
	docs := make([]codemode.Document, 0, len(c.entries))
	for i := range c.entries {
		e := &c.entries[i]
		c.byPath[e.Path] = e
		docs = append(docs, codemode.Document{Path: e.Path, Text: e.Path + " " + e.Description + " " + schemaWords(e.Input)})
	}
	c.index = codemode.NewIndex(docs)
	if s.cats == nil {
		s.cats = map[string]*catalog{}
	}
	s.cats[key] = c
	return c
}

func schemaToMap(v any) any {
	if v == nil {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	var m any
	if json.Unmarshal(b, &m) != nil {
		return nil
	}
	return m
}

// schemaWords collects property names and descriptions for search.
func schemaWords(schema any) string {
	m, ok := schema.(map[string]any)
	if !ok {
		return ""
	}
	var b strings.Builder
	if d, ok := m["description"].(string); ok {
		b.WriteString(d + " ")
	}
	if props, ok := m["properties"].(map[string]any); ok {
		for name, p := range props {
			b.WriteString(name + " ")
			if pm, ok := p.(map[string]any); ok {
				if d, ok := pm["description"].(string); ok {
					b.WriteString(d + " ")
				}
				if enum, ok := pm["enum"].([]any); ok {
					for _, e := range enum {
						fmt.Fprintf(&b, "%v ", e)
					}
				}
			}
		}
	}
	return b.String()
}

// ------------------------------------------------------------- discovery

type searchHit struct {
	Path        string  `json:"path"`
	Kind        string  `json:"kind"`
	Description string  `json:"description"`
	Score       float64 `json:"score"`
}

func (s *Server) codeSearch(ctx context.Context, server string, args json.RawMessage) (json.RawMessage, error) {
	var pos []json.RawMessage
	if err := json.Unmarshal(args, &pos); err != nil || len(pos) == 0 {
		return nil, errors.New(`search(query, {limit?}) needs a query string, e.g. await search("split a pane")`)
	}
	var query string
	if err := json.Unmarshal(pos[0], &query); err != nil || strings.TrimSpace(query) == "" {
		return nil, errors.New("search: query must be a non-empty string")
	}
	limit := codeSearchDefault
	if len(pos) > 1 {
		var o struct {
			Limit int `json:"limit"`
		}
		_ = json.Unmarshal(pos[1], &o)
		if o.Limit > 0 {
			limit = o.Limit
		}
	}
	if limit > codeSearchMax {
		limit = codeSearchMax
	}
	cat := s.catalogFor(ctx, server)
	matches := cat.index.Search(query, codeSearchMax)
	hits := make([]searchHit, 0, len(matches))
	for _, m := range matches {
		e := cat.byPath[m.Path]
		hits = append(hits, searchHit{Path: e.Path, Kind: e.Kind, Description: firstSentence(e.Description), Score: round2(m.Score)})
	}
	total := len(hits)
	truncated := total > limit
	if truncated {
		hits = hits[:limit]
	}
	out := map[string]any{"results": hits, "total": total, "truncated": truncated}
	if cat.apiErr != "" {
		out["warning"] = "server API methods are not searchable right now: " + cat.apiErr
	}
	if total == 0 {
		out["hint"] = fmt.Sprintf("No match. Try other words, or describe(%q) to list every tool and describe(\"api\") for every server method.", codeNamespace)
	}
	return json.Marshal(out)
}

func round2(f float64) float64 { return float64(int(f*100+0.5)) / 100 }

func (s *Server) codeDescribe(ctx context.Context, server string, args json.RawMessage) (json.RawMessage, error) {
	var pos []json.RawMessage
	if err := json.Unmarshal(args, &pos); err != nil || len(pos) == 0 {
		return nil, fmt.Errorf(`describe(target) needs a path such as %q, "api.session.view", "block.pwd", or a namespace: %q, "api", "block"`, codeNamespace+".capture", codeNamespace)
	}
	var target string
	if err := json.Unmarshal(pos[0], &target); err != nil {
		return nil, errors.New("describe: target must be a string")
	}
	target = strings.TrimSpace(target)
	cat := s.catalogFor(ctx, server)

	switch target {
	case codeNamespace, "", "tools":
		var members []codemode.Member
		for _, t := range s.tools {
			members = append(members, codemode.Member{Name: t.short, Description: t.tool.Description, Input: schemaToMap(t.tool.InputSchema)})
		}
		return json.Marshal(map[string]any{"path": codeNamespace, "kind": "namespace", "description": "Rex tools callable from scripts; every method takes one object argument and resolves to the tool's result.", "types": codemode.Declaration(codeNamespace, members)})
	case "api", "block":
		kind := "api_method"
		if target == "block" {
			kind = "block_method"
		}
		var lines []string
		for _, e := range cat.entries {
			if e.Kind == kind {
				lines = append(lines, e.Path+": "+firstSentence(e.Description))
			}
		}
		sort.Strings(lines)
		out := map[string]any{"path": target, "kind": "namespace", "members": lines, "hint": "describe(\"" + target + ".<name>\") gives the argument and result types and how to call it."}
		if cat.apiErr != "" {
			out["warning"] = cat.apiErr
		}
		return json.Marshal(out)
	}

	if t := s.findTool(target); t != nil {
		m := codemode.Member{Name: t.short, Description: t.tool.Description, Input: schemaToMap(t.tool.InputSchema)}
		return json.Marshal(map[string]any{
			"path":        codeNamespace + "." + t.short,
			"kind":        "tool",
			"description": strings.TrimSpace(t.tool.Title + ". " + t.tool.Description),
			"types":       codemode.Declaration(codeNamespace, []codemode.Member{m}),
			"call":        fmt.Sprintf("await %s.%s({...})", codeNamespace, t.short),
		})
	}
	if e, ok := cat.byPath[target]; ok {
		var types strings.Builder
		if e.Input != nil {
			types.WriteString("type Args = " + codemode.TypeOf(e.Input, "") + ";\n")
		}
		if e.Output != nil {
			types.WriteString("type Result = " + codemode.TypeOf(e.Output, "") + ";")
		}
		out := map[string]any{"path": e.Path, "kind": e.Kind, "description": e.Description, "types": strings.TrimSpace(types.String())}
		for k, v := range e.Extra {
			out[k] = v
		}
		return json.Marshal(out)
	}
	// Not found: suggest.
	var sugg []string
	for _, m := range cat.index.Search(target, 5) {
		sugg = append(sugg, m.Path)
	}
	msg := fmt.Sprintf("describe: %q not found.", target)
	if len(sugg) > 0 {
		msg += " Did you mean: " + strings.Join(sugg, ", ") + "?"
	} else {
		msg += fmt.Sprintf(" Use search(\"...\") or describe(%q), describe(\"api\"), describe(\"block\").", codeNamespace)
	}
	if cat.apiErr != "" {
		msg += " (" + cat.apiErr + ")"
	}
	return nil, errors.New(msg)
}

// -------------------------------------------------------------- rex_code

type codeIn struct {
	Code    string `json:"code" jsonschema:"JavaScript source, run as the body of an async function. Use await on every tool call; return the value to report; console.log for notes."`
	Timeout string `json:"timeout,omitempty" jsonschema:"Wall-clock limit for the whole script, e.g. 2m. Default 60s, max 10m. Raise it when the script waits on long commands."`
	Server  string `json:"server,omitempty" jsonschema:"Rex host label or address that tools called from the script default to"`
}

func (s *Server) codeDescription() string {
	names := make([]string, 0, len(s.tools))
	for _, t := range s.tools {
		names = append(names, t.short)
	}
	return fmt.Sprintf(`Run JavaScript that drives Rex. The code is the body of an async function in a sandbox (no network, filesystem, timers, or imports); only its return value and console output come back, so filter and summarise data in code instead of returning it raw.

Tools are async methods on the global `+"`%s`"+`, each taking one object argument: %s. Example: `+"`const r = await %s.run({argv: [\"ls\"], wait: \"10s\"}); return r.exit_code;`"+`. Independent calls run in parallel with Promise.all. A failed call throws an Error with the tool's message; catch it when a fallback exists.

Discover from inside the script, not from memory: `+"`await search(\"what you need\")`"+` returns matching tools, server API methods (api.*), and pane methods (block.*) with paths; `+"`await describe(path)`"+` returns TypeScript types and how to call it (describe(\"%s\") lists every tool). The result of describe is data to read; print it with console.log or return it, then write the next script.

Use this for anything that takes more than one step: inspect-then-act, loops over panes, waiting on processes, or building a report. Verify outcomes in the same script (capture a pane after sending to it).`, codeNamespace, strings.Join(names, ", "), codeNamespace, codeNamespace)
}

func (s *Server) registerCode() {
	tool := &mcp.Tool{
		Name:        "rex_code",
		Title:       "Script Rex with JavaScript",
		Description: s.codeDescription(),
		Annotations: &mcp.ToolAnnotations{OpenWorldHint: ptr(false)},
	}
	mcp.AddTool(s.mcp, tool, func(ctx context.Context, _ *mcp.CallToolRequest, in codeIn) (*mcp.CallToolResult, any, error) {
		if strings.TrimSpace(in.Code) == "" {
			return nil, nil, errors.New("code is required")
		}
		wait, err := parseDuration(in.Timeout, codeDefaultWait)
		if err != nil {
			return nil, nil, err
		}
		if wait > codeMaxWait {
			wait = codeMaxWait
		}
		tools := make([]codemode.Tool, 0, len(s.tools))
		for _, t := range s.tools {
			t := t
			tools = append(tools, codemode.Tool{Name: t.tool.Name, JSName: t.short, Call: func(ctx context.Context, args json.RawMessage) (json.RawMessage, error) {
				if in.Server != "" {
					args = withDefaultServer(args, in.Server)
				}
				res, err := t.call(ctx, args)
				return unwrapResult(res, err)
			}})
		}
		globals := map[string]codemode.HostFunc{
			"search": func(ctx context.Context, args json.RawMessage) (json.RawMessage, error) {
				return s.codeSearch(ctx, in.Server, args)
			},
			"describe": func(ctx context.Context, args json.RawMessage) (json.RawMessage, error) {
				return s.codeDescribe(ctx, in.Server, args)
			},
		}
		out, err := codemode.Run(ctx, in.Code, tools, globals, codemode.Options{Namespace: codeNamespace, Timeout: wait, MaxLogChars: codeMaxLogs})
		return s.codeResult(out, err, wait), nil, nil
	})
}

// withDefaultServer adds server to a tool argument object when it has none.
func withDefaultServer(args json.RawMessage, server string) json.RawMessage {
	var m map[string]any
	if json.Unmarshal(args, &m) != nil || m == nil {
		return args
	}
	if _, ok := m["server"]; ok {
		return args
	}
	m["server"] = server
	b, err := json.Marshal(m)
	if err != nil {
		return args
	}
	return b
}

func (s *Server) codeResult(out codemode.Output, err error, wait time.Duration) *mcp.CallToolResult {
	var b strings.Builder
	structured := map[string]any{}
	var logs []string
	var scriptErr *codemode.ScriptError
	var timeoutErr *codemode.TimeoutError
	switch {
	case err == nil:
		text, truncated := codemode.Clip(string(out.Result), codeMaxResult)
		fmt.Fprintf(&b, "Script completed in %s with %d tool call(s).\n", out.Elapsed.Round(time.Millisecond), out.Calls)
		if string(out.Result) != "null" {
			b.WriteString("<result>\n" + text + "\n</result>\n")
		} else {
			b.WriteString("The script returned nothing. Return a value to report results.\n")
		}
		structured["ok"] = true
		structured["result"] = out.Result
		structured["calls"] = out.Calls
		structured["elapsed_ms"] = out.Elapsed.Milliseconds()
		structured["truncated"] = truncated
		logs = out.Logs
	case errors.As(err, &scriptErr):
		fmt.Fprintf(&b, "Script failed after %s with %d tool call(s):\n%s\n", scriptErr.Elapsed.Round(time.Millisecond), scriptErr.Calls, scriptErr.Message)
		structured["ok"] = false
		structured["error"] = scriptErr.Message
		structured["calls"] = scriptErr.Calls
		logs = scriptErr.Logs
	case errors.As(err, &timeoutErr):
		fmt.Fprintf(&b, "Script timed out after %s with %d tool call(s) started. Console output is lost on timeout. Pass a longer timeout (max %s), or split the work across scripts.\n", wait, timeoutErr.Calls, codeMaxWait)
		structured["ok"] = false
		structured["error"] = "timeout"
		structured["calls"] = timeoutErr.Calls
	default:
		fmt.Fprintf(&b, "Sandbox error: %v\n", err)
		structured["ok"] = false
		structured["error"] = err.Error()
	}
	if len(logs) > 0 {
		b.WriteString("<console_output>\n" + strings.Join(logs, "\n") + "\n</console_output>\n")
		structured["logs"] = logs
	}
	res := textResult(strings.TrimRight(b.String(), "\n"), structured)
	res.IsError = err != nil
	return res
}

// registerCodeResources exposes the generated declarations for clients that
// want to show them.
func (s *Server) registerCodeResources() {
	s.mcp.AddResource(&mcp.Resource{
		URI:         "rex://code/types",
		Name:        "code-types",
		Title:       "TypeScript declarations for rex_code",
		Description: "The rex namespace that scripts passed to rex_code can call, as TypeScript declarations.",
		MIMEType:    "text/x.typescript",
	}, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		var members []codemode.Member
		for _, t := range s.tools {
			members = append(members, codemode.Member{Name: t.short, Description: t.tool.Description, Input: schemaToMap(t.tool.InputSchema)})
		}
		text := "// Globals available to rex_code scripts.\ndeclare function search(query: string, opts?: { limit?: number }): Promise<{ results: { path: string; kind: string; description: string; score: number }[]; total: number; truncated: boolean }>;\ndeclare function describe(path: string): Promise<{ path: string; kind: string; description: string; types?: string; call?: string }>;\n\n" + codemode.Declaration(codeNamespace, members)
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: req.Params.URI, MIMEType: "text/x.typescript", Text: text}}}, nil
	})
}

// warmSandbox compiles the sandbox in the background so the first script is fast.
func warmSandbox() {
	var once sync.Once
	once.Do(func() { go codemode.Warm() })
}
