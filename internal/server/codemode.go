package server

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	codemode "github.com/thehumanworks/codemode-go"
	"github.com/thehumanworks/codemode-go/catalog"
	"github.com/thehumanworks/codemode-go/mcptool"
)

// Code mode comes from github.com/thehumanworks/codemode-go: one tool,
// rex_code, runs a JavaScript program in a sandbox. The program calls the
// other tools as rex.<name>(args) and discovers them, the server API
// methods (api.*) and the pane methods (block.*) with search() and
// describe(). This file only adds what is Rex-specific: the catalogue of
// API and block methods from rex api list, and the per-call server override.

const (
	CodeModeOn   = "on"
	CodeModeOnly = "only"
	CodeModeOff  = "off"

	codeNamespace  = "rex"
	codeCatalogTTL = 10 * time.Minute
)

// ValidCodeMode reports whether mode is a known code mode setting.
func ValidCodeMode(mode string) bool {
	return mode == CodeModeOn || mode == CodeModeOnly || mode == CodeModeOff
}

// newCodeRegistry builds the registry every tool registers through.
func (s *Server) newCodeRegistry() *mcptool.Registry {
	return mcptool.New(s.mcp, mcptool.Options{
		Name:        "rex_code",
		Namespace:   codeNamespace,
		StripPrefix: "rex_",
		Mode:        mcptool.Mode(s.cfg.CodeMode),
		Title:       "Script Rex with JavaScript",
		Description: codeDescription(),
		Annotations: &mcp.ToolAnnotations{OpenWorldHint: ptr(false)},
		Params: map[string]*jsonschema.Schema{
			"server": {Type: "string", Description: "Saved host label (see rex_hosts) or server address that tool calls in the script default to. Remote calls inherit no session or pane from the caller."},
		},
		Prepare:        s.prepareCode,
		Sandbox:        codemode.Options{Timeout: 60 * time.Second, MaxLogChars: 16 << 10},
		MaxTimeout:     10 * time.Minute,
		MaxResultChars: 24 << 10,
		TypesURI:       "rex://code/types",
	})
}

// addTool registers a tool with the MCP server (unless code mode is "only")
// and records it for scripts. Every tool goes through here.
func addTool[In any](s *Server, t *mcp.Tool, h mcp.ToolHandlerFor[In, any]) {
	mcptool.AddTool(s.code, t, h)
}

func codeDescription() string {
	return fmt.Sprintf(`Run JavaScript that drives Rex. The code is the body of an async function in a sandbox (no network, filesystem, timers, or imports); only its return value and console output come back, so filter and summarise data in code instead of returning it raw.

Tools are async methods on the global `+"`%s`"+`, each taking one object argument: whoami, inspect, hosts, run, capture, send, wait, session, layout, client, events, do, api. Example: `+"`const r = await %s.run({command: [\"ls\"], wait: \"10s\"}); return r.exit_code;`"+`. Independent calls run in parallel with Promise.all. A failed call throws an Error with the tool's message; catch it when a fallback exists.

Discover from inside the script, not from memory: `+"`await search(\"what you need\")`"+` returns matching tools, server API methods (api.*), and pane methods (block.*) with paths; `+"`await describe(path)`"+` returns TypeScript types and how to call it (describe(\"%s\") lists every tool). The result of describe is data to read; print it with console.log or return it, then write the next script.

Use this for anything that takes more than one step: inspect-then-act, loops over panes, waiting on processes, or building a report. Verify outcomes in the same script (capture a pane after sending to it).

The server argument makes every call in the script go to that saved host (see rex.hosts) unless a call names its own server. On another host nothing is inherited from the caller's session or pane: pass session and block explicitly.`, codeNamespace, codeNamespace, codeNamespace)
}

// prepareCode runs before each script: it resolves the server override and
// adds the API and block methods of that server to the catalogue.
func (s *Server) prepareCode(ctx context.Context, args map[string]any) (*mcptool.RunConfig, error) {
	server, _ := args["server"].(string)
	server = strings.TrimSpace(server)
	entries, warning := s.apiCatalog(ctx, server)
	cfg := &mcptool.RunConfig{Entries: entries, Warning: warning}
	if server != "" {
		cfg.Args = func(_ string, args json.RawMessage) json.RawMessage { return withDefaultServer(args, server) }
	}
	return cfg, nil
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

// apiCatalogue is the cached list of API and block methods for one server.
type apiCatalog struct {
	entries []catalog.Entry
	warning string
	built   time.Time
}

// apiCatalog returns the server API methods and block methods from rex api
// list as catalogue entries, cached briefly per server override. When the
// listing fails the entries are empty and the warning says why; the next
// call retries.
func (s *Server) apiCatalog(ctx context.Context, server string) ([]catalog.Entry, string) {
	s.catMu.Lock()
	defer s.catMu.Unlock()
	if c, ok := s.cats[server]; ok && time.Since(c.built) < codeCatalogTTL {
		return c.entries, c.warning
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
	c := &apiCatalog{built: time.Now()}
	if err := s.target(server).cli.RunJSON(lctx, &doc, "api", "list", "--json"); err != nil {
		c.warning = "server API methods are not searchable right now: " + toolErr(err).Error()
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
		c.entries = append(c.entries, catalog.Entry{Path: "api." + m.Name, Kind: "api_method", Description: m.Description, Input: m.InputSchema, Output: m.OutputSchema, Extra: extra})
	}
	seen := map[string]int{}
	for _, bt := range doc.BlockTypes {
		for _, m := range bt.Methods {
			path := "block." + m.Name
			if i, ok := seen[path]; ok {
				c.entries[i].Description += " Also provided by " + bt.Creator + "."
				continue
			}
			extra := map[string]any{
				"block_type": bt.Creator,
				"call":       fmt.Sprintf("await %s.api({op: \"call\", block: \"<pane id>\", method: %q, args: {...}})", codeNamespace, m.Name),
			}
			if m.ValidationNotes != nil {
				extra["validation_notes"] = m.ValidationNotes
			}
			seen[path] = len(c.entries)
			c.entries = append(c.entries, catalog.Entry{Path: path, Kind: "block_method", Description: fmt.Sprintf("%s (block method of %s panes)", m.Description, bt.Creator), Input: m.ArgsSchema, Output: m.OutputSchema, Extra: extra})
		}
	}
	if s.cats == nil {
		s.cats = map[string]*apiCatalog{}
	}
	s.cats[server] = c
	return c.entries, c.warning
}
