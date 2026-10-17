package server

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// --------------------------------------------------------------- session

type sessionIn struct {
	Action      string   `json:"action" jsonschema:"list, create, rename, move, or kill"`
	Label       string   `json:"label,omitempty" jsonschema:"Session label for create or rename: two to four lowercase hyphenated words naming the work"`
	Cwd         string   `json:"cwd,omitempty" jsonschema:"Working directory of the first terminal (create)"`
	WindowLabel string   `json:"window_label,omitempty" jsonschema:"Label of the first tab (create)"`
	Command     []string `json:"command,omitempty" jsonschema:"Program for the first terminal instead of a shell (create)"`
	KeepOpen    bool     `json:"keep_open,omitempty" jsonschema:"Keep the first terminal open after its command exits (create)"`
	Shell       string   `json:"shell,omitempty" jsonschema:"Shell whose login environment runs the command; none starts it directly (create)"`
	Session     string   `json:"session,omitempty" jsonschema:"Session to rename or move: ID, label, or position. Defaults to the caller's session."`
	Sessions    []string `json:"sessions,omitempty" jsonschema:"Sessions to kill. Each is destroyed with every tab and pane in it."`
	Before      string   `json:"before,omitempty" jsonschema:"Move immediately before this session"`
	After       string   `json:"after,omitempty" jsonschema:"Move immediately after this session"`
	Index       int      `json:"index,omitempty" jsonschema:"Move to this one-based position; past the end means last"`
	Server      string   `json:"server,omitempty" jsonschema:"Rex host label or address instead of the default server"`
}

func (s *Server) registerSession() {
	schema := schemaFor[sessionIn](func(sc *jsonschema.Schema) {
		enum(sc, "action", "list", "create", "rename", "move", "kill")
	})
	addTool(s, &mcp.Tool{
		Name:        "rex_session",
		Title:       "Manage sessions",
		Description: "List sessions, create a session with a first tab, rename a session, reorder sessions, or kill sessions. Creating does not display the session in an app; use rex_client action=do name=session.select for that. Kill destroys every tab and pane in the session.",
		Annotations: destructive,
		InputSchema: schema,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in sessionIn) (*mcp.CallToolResult, any, error) {
		tg := s.target(in.Server)
		cli := tg.cli
		switch in.Action {
		case "list", "":
			var v any
			if err := cli.RunJSON(ctx, &v, "ls", "--json"); err != nil {
				return nil, nil, tg.toolErr(ctx, err)
			}
			if m, ok := v.(map[string]any); ok && tg.remote {
				m["server"] = tg.server
			}
			return jsonResult(v), nil, nil
		case "create":
			args := []string{"new"}
			if in.Label != "" {
				args = append(args, in.Label)
			}
			args = append(args, flag("-c", in.Cwd)...)
			args = append(args, flag("--window", in.WindowLabel)...)
			if in.KeepOpen {
				args = append(args, "--keep-open")
			}
			args = append(args, flag("--shell", in.Shell)...)
			args = append(args, "--json")
			if len(in.Command) > 0 {
				args = append(args, "--")
				args = append(args, in.Command...)
			}
			var v struct {
				SessionID      string `json:"session_id"`
				InitialWindows []struct {
					WindowID string   `json:"window_id"`
					BlockIDs []string `json:"block_ids"`
				} `json:"initial_windows"`
			}
			if err := cli.RunJSON(ctx, &v, args...); err != nil {
				return nil, nil, tg.toolErr(ctx, err)
			}
			out := tg.annotate(map[string]any{"session_id": v.SessionID, "label": in.Label})
			if len(v.InitialWindows) > 0 {
				out["window_id"] = v.InitialWindows[0].WindowID
				out["block_ids"] = v.InitialWindows[0].BlockIDs
				if len(v.InitialWindows[0].BlockIDs) > 0 {
					out["block_id"] = v.InitialWindows[0].BlockIDs[0]
				}
			}
			if tg.remote {
				out["hint"] = "Pass session=" + v.SessionID + " and server=" + tg.server + " to later calls; the session lives on that host and cwd was a path there. The caller's own session is unchanged."
			} else {
				out["hint"] = "Pass session=" + v.SessionID + " to later calls. The caller's own session is unchanged."
			}
			return jsonResult(out), nil, nil
		case "rename":
			if in.Label == "" {
				return nil, nil, fmt.Errorf("label is required")
			}
			sel, err := tg.needSession(in.Session)
			if err != nil {
				return nil, nil, err
			}
			if _, err := cli.Run(ctx, "session", "rename", sel, in.Label); err != nil {
				return nil, nil, tg.toolErr(ctx, err)
			}
			return jsonResult(tg.annotate(map[string]any{"ok": true, "session": sel, "label": in.Label})), nil, nil
		case "move":
			sel, err := tg.sessionArg(in.Session)
			if err != nil {
				return nil, nil, err
			}
			args := []string{"session", "move"}
			if sel != "" {
				args = append(args, sel)
			}
			switch {
			case in.Before != "":
				args = append(args, "--before", in.Before)
			case in.After != "":
				args = append(args, "--after", in.After)
			case in.Index > 0:
				args = append(args, "--index", strconv.Itoa(in.Index))
			default:
				return nil, nil, fmt.Errorf("move needs before, after, or index")
			}
			if _, err := cli.Run(ctx, args...); err != nil {
				return nil, nil, tg.toolErr(ctx, err)
			}
			return jsonResult(tg.annotate(map[string]any{"ok": true, "session": sel})), nil, nil
		case "kill":
			targets := in.Sessions
			if len(targets) == 0 && in.Session != "" {
				targets = []string{in.Session}
			}
			if len(targets) == 0 {
				return nil, nil, fmt.Errorf("sessions is required; the caller's session is never killed implicitly")
			}
			if _, err := cli.Run(ctx, append([]string{"kill"}, targets...)...); err != nil {
				return nil, nil, tg.toolErr(ctx, err)
			}
			return jsonResult(tg.annotate(map[string]any{"ok": true, "killed": targets})), nil, nil
		}
		return nil, nil, fmt.Errorf("unknown action %q", in.Action)
	})
}

// ---------------------------------------------------------------- layout

type layoutIn struct {
	Action    string   `json:"action" jsonschema:"focus, zoom, move, swap, rename, close, or tab_move"`
	Kind      string   `json:"kind,omitempty" jsonschema:"Whether target names a pane (block) or a tab (window), for focus, rename, and close. Default block."`
	Target    string   `json:"target,omitempty" jsonschema:"Pane or tab to act on: ID, label, ID suffix, or a tab's one-based position. Defaults to the caller's pane."`
	Targets   []string `json:"targets,omitempty" jsonschema:"Several panes or tabs to close"`
	Direction string   `json:"direction,omitempty" jsonschema:"focus: left, right, up, down, next, prev. move: right, left, above, below (side of the anchor)."`
	Anchor    string   `json:"anchor,omitempty" jsonschema:"Pane to move the target next to (move)"`
	Other     string   `json:"other,omitempty" jsonschema:"Pane to swap with (swap)"`
	Ratio     int      `json:"ratio,omitempty" jsonschema:"Percent of the resulting split given to the moved pane, 1-99 (move)"`
	Zoom      string   `json:"zoom,omitempty" jsonschema:"on maximizes the pane in its tab, off restores the layout, toggle flips (zoom). Default toggle."`
	Label     string   `json:"label,omitempty" jsonschema:"New label (rename)"`
	Wrap      bool     `json:"wrap,omitempty" jsonschema:"Continue from the other side at the edge (focus with a direction)"`
	Before    string   `json:"before,omitempty" jsonschema:"Move the tab before this tab (tab_move)"`
	After     string   `json:"after,omitempty" jsonschema:"Move the tab after this tab (tab_move)"`
	Index     int      `json:"index,omitempty" jsonschema:"Move the tab to this one-based position (tab_move)"`
	Session   string   `json:"session,omitempty" jsonschema:"Session ID or label. Defaults to the caller's session."`
	Window    string   `json:"window,omitempty" jsonschema:"Window (tab) to scope pane lookups to"`
	Server    string   `json:"server,omitempty" jsonschema:"Rex host label or address instead of the default server"`
}

func (s *Server) registerLayout() {
	schema := schemaFor[layoutIn](func(sc *jsonschema.Schema) {
		enum(sc, "action", "focus", "zoom", "move", "swap", "rename", "close", "tab_move")
		enum(sc, "kind", "block", "window")
		enum(sc, "zoom", "on", "off", "toggle")
	})
	addTool(s, &mcp.Tool{
		Name:        "rex_layout",
		Title:       "Arrange panes and tabs",
		Description: "Focus a pane or tab (by target or direction), zoom a pane to fill its tab, move a pane beside another (also across tabs), swap two panes, rename a pane or tab, close panes or tabs, or reorder tabs. Moving preserves the running program. Closing is destructive: close only what the request names.",
		Annotations: destructive,
		InputSchema: schema,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in layoutIn) (*mcp.CallToolResult, any, error) {
		tg := s.target(in.Server)
		cli := tg.cli
		session, err := tg.sessionArg(in.Session)
		if err != nil {
			return nil, nil, err
		}
		sessionScope := flag("-s", session)
		scope := append(append([]string{}, sessionScope...), flag("-w", in.Window)...)
		// Pane targets default to the caller's pane only locally.
		paneOr := func(v string) string { return tg.blockOr(v) }
		kind := in.Kind
		if kind == "" {
			kind = "block"
		}
		ok := func(extra map[string]any) (*mcp.CallToolResult, any, error) {
			out := tg.annotate(map[string]any{"ok": true, "action": in.Action})
			for k, v := range extra {
				out[k] = v
			}
			return jsonResult(out), nil, nil
		}
		switch in.Action {
		case "focus":
			var args []string
			if kind == "window" && (in.Direction == "next" || in.Direction == "prev" || in.Target != "") {
				args = append([]string{"window", "focus"}, sessionScope...)
				if in.Direction != "" {
					args = append(args, in.Direction)
				} else {
					args = append(args, in.Target)
				}
			} else {
				args = append([]string{"focus"}, scope...)
				switch {
				case in.Direction != "":
					args = append(args, in.Direction)
				case in.Target != "":
					args = append(args, in.Target)
				default:
					return nil, nil, fmt.Errorf("focus needs target or direction")
				}
			}
			if in.Wrap {
				args = append(args, "--wrap")
			}
			if _, err := cli.Run(ctx, args...); err != nil {
				return nil, nil, tg.toolErr(ctx, err)
			}
			return ok(map[string]any{"target": in.Target, "direction": in.Direction})
		case "zoom":
			if paneOr(in.Target) == "" && tg.remote {
				return nil, nil, fmt.Errorf("target is required when server is set: the caller's pane belongs to the local server, not to %s", tg.label())
			}
			args := append([]string{"zoom"}, scope...)
			if t := paneOr(in.Target); t != "" {
				args = append(args, t)
			}
			switch in.Zoom {
			case "on":
				args = append(args, "--on")
			case "off":
				args = append(args, "--off")
			}
			if _, err := cli.Run(ctx, args...); err != nil {
				return nil, nil, tg.toolErr(ctx, err)
			}
			return ok(map[string]any{"target": paneOr(in.Target), "zoom": firstNonEmpty(in.Zoom, "toggle")})
		case "move":
			if in.Direction == "" || in.Anchor == "" {
				return nil, nil, fmt.Errorf("move needs direction and anchor")
			}
			if paneOr(in.Target) == "" && tg.remote {
				return nil, nil, fmt.Errorf("target is required when server is set: the caller's pane belongs to the local server, not to %s", tg.label())
			}
			args := append([]string{"move"}, scope...)
			if t := paneOr(in.Target); t != "" {
				args = append(args, t)
			}
			args = append(args, in.Direction, in.Anchor)
			if in.Ratio != 0 {
				args = append(args, "--ratio", strconv.Itoa(in.Ratio))
			}
			if _, err := cli.Run(ctx, args...); err != nil {
				return nil, nil, tg.toolErr(ctx, err)
			}
			return ok(map[string]any{"target": paneOr(in.Target), "anchor": in.Anchor, "direction": in.Direction})
		case "swap":
			t := paneOr(in.Target)
			if t == "" || in.Other == "" {
				return nil, nil, fmt.Errorf("swap needs target and other")
			}
			if _, err := cli.Run(ctx, append(append([]string{"swap"}, scope...), t, in.Other)...); err != nil {
				return nil, nil, tg.toolErr(ctx, err)
			}
			return ok(map[string]any{"target": t, "other": in.Other})
		case "rename":
			if in.Label == "" {
				return nil, nil, fmt.Errorf("rename needs label")
			}
			var args []string
			if kind == "window" {
				args = append([]string{"window", "rename"}, sessionScope...)
				if in.Target != "" {
					args = append(args, in.Target)
				}
			} else {
				args = append([]string{"block", "rename"}, scope...)
				if t := paneOr(in.Target); t != "" {
					args = append(args, t)
				}
			}
			args = append(args, in.Label)
			if _, err := cli.Run(ctx, args...); err != nil {
				return nil, nil, tg.toolErr(ctx, err)
			}
			return ok(map[string]any{"kind": kind, "target": in.Target, "label": in.Label})
		case "close":
			targets := in.Targets
			if len(targets) == 0 && in.Target != "" {
				targets = []string{in.Target}
			}
			if len(targets) == 0 {
				return nil, nil, fmt.Errorf("close needs target or targets; the caller's own pane is never closed implicitly")
			}
			var args []string
			if kind == "window" {
				args = append([]string{"window", "close"}, sessionScope...)
			} else {
				args = append([]string{"block", "close"}, scope...)
			}
			args = append(args, targets...)
			if _, err := cli.Run(ctx, args...); err != nil {
				return nil, nil, tg.toolErr(ctx, err)
			}
			return ok(map[string]any{"kind": kind, "closed": targets})
		case "tab_move":
			args := append([]string{"window", "move"}, sessionScope...)
			if in.Target != "" {
				args = append(args, in.Target)
			}
			switch {
			case in.Before != "":
				args = append(args, "--before", in.Before)
			case in.After != "":
				args = append(args, "--after", in.After)
			case in.Index > 0:
				args = append(args, "--index", strconv.Itoa(in.Index))
			default:
				return nil, nil, fmt.Errorf("tab_move needs before, after, or index")
			}
			if _, err := cli.Run(ctx, args...); err != nil {
				return nil, nil, tg.toolErr(ctx, err)
			}
			return ok(map[string]any{"target": in.Target})
		}
		return nil, nil, fmt.Errorf("unknown action %q", in.Action)
	})
}

// ---------------------------------------------------------------- client

type clientIn struct {
	Action  string         `json:"action" jsonschema:"list connected apps; inspect one app; actions lists what an app can do; do performs one of its actions"`
	Client  string         `json:"client,omitempty" jsonschema:"App to act on: label, ID, or ID suffix. When omitted and exactly one app is connected, that app is used."`
	Name    string         `json:"name,omitempty" jsonschema:"Action name for do, such as session.select, client.tab.goto, client.font.increase, client.sidebar.toggle, pane.split"`
	Args    map[string]any `json:"args,omitempty" jsonschema:"Arguments for the action, checked against its schema, e.g. {\"session_id\":\"session:...\"} or {\"index\":2}"`
	Session string         `json:"session,omitempty" jsonschema:"For list: only apps attached to this session"`
	All     bool           `json:"all,omitempty" jsonschema:"For list: include command-line clients"`
	Full    bool           `json:"full,omitempty" jsonschema:"For actions: include argument schemas and categories"`
	Server  string         `json:"server,omitempty" jsonschema:"Rex host label or address instead of the default server"`
}

func (s *Server) registerClient() {
	schema := schemaFor[clientIn](func(sc *jsonschema.Schema) {
		enum(sc, "action", "list", "inspect", "actions", "do")
	})
	addTool(s, &mcp.Tool{
		Name:        "rex_client",
		Title:       "Control a connected Rex app",
		Description: "Work with clients: the Rex apps connected to the server. List them, inspect one, list the actions an app offers, or perform an app action to control its interface: show a session (session.select), go to a tab (client.tab.goto), change font size, toggle the sidebar, reload config. Check actions first; they vary by app and version. Actions that close windows, install updates, pair devices, or change hosts need an explicit user request.",
		Annotations: additive,
		InputSchema: schema,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in clientIn) (*mcp.CallToolResult, any, error) {
		tg := s.target(in.Server)
		cli := tg.cli
		clientFlag := flag("-C", in.Client)
		switch in.Action {
		case "list", "":
			args := []string{"client", "ls", "--json"}
			args = append(args, flag("-s", in.Session)...)
			if in.All {
				args = append(args, "--all")
			}
			var v struct {
				Clients []map[string]any `json:"clients"`
			}
			if err := cli.RunJSON(ctx, &v, args...); err != nil {
				return nil, nil, tg.toolErr(ctx, err)
			}
			var out []map[string]any
			for _, c := range v.Clients {
				info, _ := c["info"].(map[string]any)
				if info == nil || (info["kind"] == "cli" && !in.All) {
					continue
				}
				out = append(out, map[string]any{"client_id": c["client_id"], "label": info["label"], "name": info["name"], "version": info["version"], "platform": info["platform"], "kind": info["kind"], "session_ids": c["session_ids"], "connection_state": c["connection_state"]})
			}
			return jsonResult(map[string]any{"clients": out, "hint": "Pass client=<label or ID> to act on one. The label is what a person named the device."}), nil, nil
		case "inspect":
			args := append([]string{"client", "inspect"}, clientFlag...)
			args = append(args, "--json")
			var v any
			if err := cli.RunJSON(ctx, &v, args...); err != nil {
				return nil, nil, tg.toolErr(ctx, err)
			}
			return jsonResult(v), nil, nil
		case "actions":
			args := append(clientFlag, "actions", "--json")
			raw, err := cli.Run(ctx, args...)
			if err != nil {
				return nil, nil, tg.toolErr(ctx, err)
			}
			if in.Full {
				return jsonResult(rawOrText(raw)), nil, nil
			}
			var v struct {
				Actions []struct {
					Name  string `json:"name"`
					Title string `json:"title"`
					Args  *struct {
						Properties map[string]any `json:"properties"`
						Required   []string       `json:"required"`
					} `json:"args"`
				} `json:"actions"`
			}
			if err := jsonUnmarshal(raw, &v); err != nil {
				return jsonResult(rawOrText(raw)), nil, nil
			}
			var lines []string
			for _, a := range v.Actions {
				line := a.Name
				if a.Title != "" {
					line += "  " + a.Title
				}
				if a.Args != nil && len(a.Args.Properties) > 0 {
					req := map[string]bool{}
					for _, r := range a.Args.Required {
						req[r] = true
					}
					var names []string
					for n := range a.Args.Properties {
						if req[n] {
							names = append(names, n)
						} else {
							names = append(names, n+"?")
						}
					}
					sortStrings(names)
					line += "  (" + strings.Join(names, ", ") + ")"
				}
				lines = append(lines, line)
			}
			text := strings.Join(lines, "\n") + "\n\nAn argument ending in ? is optional. A title ending in … opens a dialog in the app. Pass full=true for schemas."
			return textResult(text, map[string]any{"count": len(v.Actions)}), nil, nil
		case "do":
			if in.Name == "" {
				return nil, nil, fmt.Errorf("name is required")
			}
			args := append(clientFlag, "do", in.Name)
			if a := marshalArgs(in.Args); a != "" {
				args = append(args, "--args", a)
			}
			args = append(args, "--json")
			raw, err := cli.Run(ctx, args...)
			if err != nil {
				return nil, nil, tg.toolErr(ctx, err)
			}
			return jsonResult(map[string]any{"ok": true, "action": in.Name, "result": rawOrText(raw)}), nil, nil
		}
		return nil, nil, fmt.Errorf("unknown action %q", in.Action)
	})
}
