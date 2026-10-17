package server

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func (s *Server) registerTools() {
	s.registerWhoami()
	s.registerInspect()
	s.registerHosts()
	s.registerRun()
	s.registerCapture()
	s.registerSend()
	s.registerWait()
	s.registerSession()
	s.registerLayout()
	s.registerClient()
	s.registerEvents()
	s.registerDo()
	s.registerAPI()
}

var readOnly = &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: ptr(false)}
var additive = &mcp.ToolAnnotations{DestructiveHint: ptr(false), OpenWorldHint: ptr(false)}
var destructive = &mcp.ToolAnnotations{DestructiveHint: ptr(true), OpenWorldHint: ptr(false)}

// ---------------------------------------------------------------- whoami

type whoamiIn struct {
	Server string `json:"server,omitempty" jsonschema:"Rex host label or address to query instead of the default server"`
}

func (s *Server) registerWhoami() {
	addTool(s, &mcp.Tool{
		Name:        "rex_whoami",
		Title:       "Who and where am I in Rex",
		Description: "Report the connected Rex server, the caller's identity, and the caller's own session, window, and pane. Only IDs that exist on the server are reported, so use this when inherited IDs may be stale.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in whoamiIn) (*mcp.CallToolResult, any, error) {
		tg := s.target(in.Server)
		var who map[string]any
		if err := tg.cli.RunJSON(ctx, &who, "whoami", "--json"); err != nil {
			return nil, nil, tg.toolErr(ctx, err)
		}
		out := map[string]any{"whoami": who}
		if tg.remote {
			out["remote"] = true
			out["tool_defaults"] = map[string]any{"server": tg.server}
			out["note"] = "This is another host. The caller's session and pane are on the local server and do not apply here: pass session and block explicitly, and pass server=" + tg.server + " on every call."
			return jsonResult(out), nil, nil
		}
		defaults := map[string]any{}
		if s.cfg.Session != "" {
			defaults["session"] = s.cfg.Session
		}
		if s.cfg.Block != "" {
			defaults["block"] = s.cfg.Block
		}
		if s.rex.Server != "" {
			defaults["server"] = s.rex.Server
		}
		out["tool_defaults"] = defaults
		if sid, _ := who["session_id"].(string); s.cfg.Session != "" && sid != s.cfg.Session {
			out["warning"] = "The server did not confirm the default session; pass session explicitly or call rex_inspect what=sessions."
		}
		return jsonResult(out), nil, nil
	})
}

// --------------------------------------------------------------- inspect

type inspectIn struct {
	What        string `json:"what,omitempty" jsonschema:"What to inspect. auto picks block when block is set, else session when a session is known, else sessions."`
	Session     string `json:"session,omitempty" jsonschema:"Session ID, label, or one-based position. Defaults to the caller's session."`
	Window      string `json:"window,omitempty" jsonschema:"Window (tab) ID, label, or one-based position, for what=window"`
	Block       string `json:"block,omitempty" jsonschema:"Block (pane) ID, label, or ID suffix, for what=block"`
	WithProcess bool   `json:"with_process,omitempty" jsonschema:"For what=session: also report the foreground process and working directory of every terminal pane (one extra call per pane)"`
	Full        bool   `json:"full,omitempty" jsonschema:"Include the raw rex output (layout geometry, block API schemas) in addition to the summary"`
	Server      string `json:"server,omitempty" jsonschema:"Rex host label or address instead of the default server"`
}

type sessionInspect struct {
	Revision       int    `json:"revision"`
	SessionID      string `json:"session_id"`
	Label          string `json:"label"`
	ActiveWindowID string `json:"active_window_id"`
	Windows        []struct {
		WindowID       string `json:"window_id"`
		Label          string `json:"label"`
		FocusedBlockID string `json:"focused_block_id"`
		Layers         []struct {
			LayerID string `json:"layer_id"`
			Kind    string `json:"kind"`
			Blocks  []struct {
				BlockID     string `json:"block_id"`
				Label       string `json:"label"`
				CreatorName string `json:"creator_name"`
				Flavor      string `json:"flavor"`
				Owner       string `json:"owner"`
			} `json:"blocks"`
		} `json:"layers"`
	} `json:"windows"`
}

type blockSummary struct {
	BlockID  string `json:"block_id"`
	Label    string `json:"label"`
	Flavor   string `json:"flavor"`
	Focused  bool   `json:"focused,omitempty"`
	Floating bool   `json:"floating,omitempty"`
	You      bool   `json:"you,omitempty"`
	Process  any    `json:"process,omitempty"`
}

type windowSummary struct {
	Index          int            `json:"index"`
	WindowID       string         `json:"window_id"`
	Label          string         `json:"label"`
	Active         bool           `json:"active,omitempty"`
	FocusedBlockID string         `json:"focused_block_id"`
	Blocks         []blockSummary `json:"blocks"`
}

type sessionSummary struct {
	SessionID      string          `json:"session_id"`
	Label          string          `json:"label"`
	Revision       int             `json:"revision"`
	ActiveWindowID string          `json:"active_window_id"`
	Windows        []windowSummary `json:"windows"`
}

func (s *Server) registerInspect() {
	schema := schemaFor[inspectIn](func(sc *jsonschema.Schema) {
		enum(sc, "what", "auto", "sessions", "session", "window", "block", "clients", "block_types", "server", "hosts")
		dflt(sc, "what", "auto")
	})
	addTool(s, &mcp.Tool{
		Name:        "rex_inspect",
		Title:       "Inspect Rex state",
		Description: "Read Rex state: the session list, one session's tabs and panes (with focus and optional running processes), one window, one block and its methods, connected clients, available block types, server status, or known hosts. Prefer this over guessing IDs.",
		Annotations: readOnly,
		InputSchema: schema,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in inspectIn) (*mcp.CallToolResult, any, error) {
		tg := s.target(in.Server)
		cli := tg.cli
		what := in.What
		if what == "" || what == "auto" {
			switch {
			case in.Block != "":
				what = "block"
			case in.Window != "":
				what = "window"
			case tg.sessionOr(in.Session) != "":
				what = "session"
			default:
				what = "sessions"
			}
		}
		switch what {
		case "sessions":
			var v any
			if err := cli.RunJSON(ctx, &v, "ls", "--json"); err != nil {
				return nil, nil, tg.toolErr(ctx, err)
			}
			if tg.remote {
				if m, ok := v.(map[string]any); ok {
					m["server"] = tg.server
					m["hint"] = "Pass server=" + tg.server + " with one of these session_ids to later calls."
				}
			}
			return jsonResult(v), nil, nil
		case "session":
			sel, err := tg.sessionArg(in.Session)
			if err != nil {
				return nil, nil, err
			}
			args := []string{"session", "inspect"}
			if sel != "" {
				args = append(args, sel)
			}
			args = append(args, "--json")
			raw, err := cli.Run(ctx, args...)
			if err != nil {
				return nil, nil, tg.toolErr(ctx, err)
			}
			var si sessionInspect
			if err := json.Unmarshal(raw, &si); err != nil {
				return nil, nil, fmt.Errorf("decode session: %w", err)
			}
			sum := s.summarize(si, tg)
			if in.WithProcess {
				s.attachProcesses(ctx, cli, sum)
			}
			out := tg.annotate(map[string]any{"summary": sum})
			if in.Full {
				out["raw"] = rawOrText(raw)
			}
			return jsonResult(out), nil, nil
		case "window":
			sel, err := tg.sessionArg(in.Session)
			if err != nil {
				return nil, nil, err
			}
			args := append([]string{"window", "inspect"}, flag("-s", sel)...)
			if in.Window != "" {
				args = append(args, in.Window)
			}
			args = append(args, "--json")
			raw, err := cli.Run(ctx, args...)
			if err != nil {
				return nil, nil, tg.toolErr(ctx, err)
			}
			return jsonResult(rawOrText(raw)), nil, nil
		case "block":
			sel, err := tg.sessionArg(in.Session)
			if err != nil {
				return nil, nil, err
			}
			b, err := tg.blockArg(in.Block)
			if err != nil {
				return nil, nil, err
			}
			args := append([]string{"block", "inspect"}, flag("-s", sel)...)
			args = append(args, flag("-w", in.Window)...)
			if b != "" {
				args = append(args, b)
			}
			args = append(args, "--json")
			raw, err := cli.Run(ctx, args...)
			if err != nil {
				return nil, nil, tg.toolErr(ctx, err)
			}
			var bi struct {
				SessionID string         `json:"session_id"`
				Block     map[string]any `json:"block"`
				API       struct {
					Methods map[string]struct {
						Description string `json:"description"`
					} `json:"methods"`
					Events map[string]any `json:"events"`
				} `json:"api"`
			}
			if err := json.Unmarshal(raw, &bi); err != nil || in.Full {
				return jsonResult(rawOrText(raw)), nil, nil
			}
			methods := map[string]string{}
			for name, m := range bi.API.Methods {
				methods[name] = m.Description
			}
			var evs []string
			for name := range bi.API.Events {
				evs = append(evs, name)
			}
			sort.Strings(evs)
			return jsonResult(map[string]any{"session_id": bi.SessionID, "block": bi.Block, "methods": methods, "events": evs, "hint": "Call methods with rex_api op=call block=<id> method=<name>. Pass full=true for schemas."}), nil, nil
		case "clients":
			args := []string{"client", "ls", "--json"}
			if sel := in.Session; sel != "" {
				args = append(args, "-s", sel)
			}
			var v any
			if err := cli.RunJSON(ctx, &v, args...); err != nil {
				return nil, nil, tg.toolErr(ctx, err)
			}
			return jsonResult(v), nil, nil
		case "block_types":
			raw, err := cli.Run(ctx, "block", "types", "--json")
			if err != nil {
				return nil, nil, tg.toolErr(ctx, err)
			}
			if in.Full {
				return jsonResult(rawOrText(raw)), nil, nil
			}
			var bt struct {
				Creators []struct {
					Name        string `json:"name"`
					Title       string `json:"title"`
					Description string `json:"description"`
					Flavors     []struct {
						Flavor      string `json:"flavor"`
						Title       string `json:"title"`
						Description string `json:"description"`
					} `json:"flavors"`
				} `json:"creators"`
			}
			if err := json.Unmarshal(raw, &bt); err != nil {
				return jsonResult(rawOrText(raw)), nil, nil
			}
			return jsonResult(map[string]any{"creators": bt.Creators, "hint": "Pass full=true for option schemas and methods."}), nil, nil
		case "server":
			var v any
			if err := cli.RunJSON(ctx, &v, "server", "status", "--json"); err != nil {
				return nil, nil, tg.toolErr(ctx, err)
			}
			return jsonResult(v), nil, nil
		case "hosts":
			// The hosts list is the caller's own, whichever server is named.
			var v any
			if err := s.rex.RunJSON(ctx, &v, "hosts", "--json"); err != nil {
				return nil, nil, toolErr(err)
			}
			return jsonResult(v), nil, nil
		}
		return nil, nil, fmt.Errorf("unknown what %q", what)
	})
}

func (s *Server) summarize(si sessionInspect, tg target) *sessionSummary {
	sum := &sessionSummary{SessionID: si.SessionID, Label: si.Label, Revision: si.Revision, ActiveWindowID: si.ActiveWindowID}
	for i, w := range si.Windows {
		ws := windowSummary{Index: i + 1, WindowID: w.WindowID, Label: w.Label, Active: w.WindowID == si.ActiveWindowID, FocusedBlockID: w.FocusedBlockID, Blocks: []blockSummary{}}
		for _, layer := range w.Layers {
			for _, b := range layer.Blocks {
				ws.Blocks = append(ws.Blocks, blockSummary{
					BlockID:  b.BlockID,
					Label:    b.Label,
					Flavor:   b.Flavor,
					Focused:  b.BlockID == w.FocusedBlockID,
					Floating: layer.Kind != "tiled",
					You:      !tg.remote && b.BlockID == s.cfg.Block,
				})
			}
		}
		sum.Windows = append(sum.Windows, ws)
	}
	return sum
}

type processInfo struct {
	LastExit   any `json:"last_exit"`
	Foreground *struct {
		Name string `json:"name"`
		Cwd  string `json:"cwd"`
		Pid  int    `json:"pid"`
	} `json:"foreground"`
	Child *struct {
		Name string `json:"name"`
		Pid  int    `json:"pid"`
	} `json:"child"`
}

func (s *Server) attachProcesses(ctx context.Context, cli interface {
	Run(context.Context, ...string) ([]byte, error)
}, sum *sessionSummary) {
	var wg sync.WaitGroup
	for wi := range sum.Windows {
		for bi := range sum.Windows[wi].Blocks {
			b := &sum.Windows[wi].Blocks[bi]
			if !strings.HasPrefix(b.Flavor, "com.superlogical.terminal") {
				continue
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				raw, err := cli.Run(ctx, "block", "call", "-s", sum.SessionID, "-b", b.BlockID, "process")
				if err != nil {
					b.Process = map[string]any{"error": toolErr(err).Error()}
					return
				}
				var p processInfo
				if json.Unmarshal(raw, &p) != nil {
					b.Process = rawOrText(raw)
					return
				}
				info := map[string]any{}
				if p.Foreground != nil {
					info["foreground"] = p.Foreground.Name
					info["cwd"] = p.Foreground.Cwd
					info["pid"] = p.Foreground.Pid
				} else if p.Child != nil {
					info["foreground"] = p.Child.Name
				}
				if p.LastExit != nil {
					info["last_exit"] = p.LastExit
				}
				b.Process = info
			}()
		}
	}
	wg.Wait()
}
