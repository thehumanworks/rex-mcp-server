package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/thehumanworks/rex-mcp-server/internal/rexcli"
)

// localEnv names the variables Rex reads as defaults for the session and
// pane. They describe the pane this server runs in, on the server it was
// started against, so commands sent to another host must not see them.
var localEnv = []string{"REX_SESSION", "REX_BLOCK"}

// target is the context of one tool call: the Rex server it goes to and the
// defaults that apply there.
//
// The inherited session and pane (Config.Session, Config.Block) belong to
// the server this MCP server was started against. A call whose server
// argument names another host, a saved label or an address, is remote: it
// gets no session or pane default, its rex command does not see REX_SESSION
// or REX_BLOCK, and a tool that needs an ID reports that instead of guessing.
type target struct {
	s      *Server
	cli    *rexcli.Client
	server string // the server argument as given; "" means the default server
	remote bool
}

// target resolves the server argument of a call.
func (s *Server) target(server string) target {
	server = strings.TrimSpace(server)
	t := target{s: s, server: server, cli: s.rex.With(server)}
	if t.cli != s.rex {
		t.remote = true
		t.cli = t.cli.WithoutEnv(localEnv...)
	}
	return t
}

// label names the server in messages.
func (t target) label() string {
	if t.server == "" {
		return "the default server"
	}
	return "host " + t.server
}

// sessionOr returns the session selector, or the caller's session when the
// call is local. Remote calls get no default.
func (t target) sessionOr(v string) string {
	if v != "" || t.remote {
		return v
	}
	return t.s.cfg.Session
}

// blockOr is sessionOr for the pane.
func (t target) blockOr(v string) string {
	if v != "" || t.remote {
		return v
	}
	return t.s.cfg.Block
}

// needSession is sessionOr that fails when nothing is left to use.
func (t target) needSession(v string) (string, error) {
	if sel := t.sessionOr(v); sel != "" {
		return sel, nil
	}
	if t.remote {
		return "", fmt.Errorf("session is required when server is set: the caller's session belongs to the local server, not to %s. List sessions there with rex_inspect what=sessions server=%s, or create one with rex_session action=create server=%s", t.label(), t.server, t.server)
	}
	return "", errors.New("session is required: this server has no default session (REX_SESSION is not set). Find one with rex_inspect what=sessions")
}

// needBlock is blockOr that fails when nothing is left to use.
func (t target) needBlock(v string) (string, error) {
	if sel := t.blockOr(v); sel != "" {
		return sel, nil
	}
	if t.remote {
		return "", fmt.Errorf("block is required when server is set: the caller's pane belongs to the local server, not to %s. Find a pane there with rex_inspect what=session server=%s session=<id>", t.label(), t.server)
	}
	return "", errors.New("block is required: this server has no default pane (REX_BLOCK is not set). Find one with rex_inspect")
}

// sessionArg returns the session to pass to rex: the selector, the caller's
// session for a local call, or nothing when the local default is absent and
// rex may resolve it. A remote call with no selector is an error.
func (t target) sessionArg(v string) (string, error) {
	if t.remote {
		return t.needSession(v)
	}
	return t.sessionOr(v), nil
}

// blockArg is sessionArg for the pane.
func (t target) blockArg(v string) (string, error) {
	if t.remote {
		return t.needBlock(v)
	}
	return t.blockOr(v), nil
}

// scopeArgs builds -s/-w flags with defaults applied.
func (t target) scopeArgs(session, window string) []string {
	var a []string
	a = append(a, flag("-s", t.sessionOr(session))...)
	a = append(a, flag("-w", window)...)
	return a
}

// annotate adds the server to a result map when the call was remote, so
// the agent carries the label into later calls.
func (t target) annotate(out map[string]any) map[string]any {
	if t.remote {
		out["server"] = t.server
	}
	return out
}

// toolErr is the package toolErr with a hosts hint for a remote call that
// could not connect: the label may be misspelled or the host unreachable.
func (t target) toolErr(ctx context.Context, err error) error {
	err = toolErr(err)
	if !t.remote || err == nil || !isConnectError(err) {
		return err
	}
	return fmt.Errorf("%s. %s", strings.TrimSuffix(err.Error(), "."), t.s.hostsHint(ctx, t.server))
}

// isConnectError reports whether rex failed to reach a server at all.
func isConnectError(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "connecting to Rex server") || strings.Contains(msg, "probing ")
}

// --------------------------------------------------------------- hosts

// hostsDoc is the output of rex hosts --json.
type hostsDoc struct {
	Home struct {
		Label       string `json:"label"`
		Endpoint    string `json:"endpoint"`
		ThisMachine bool   `json:"this_machine"`
		Reached     bool   `json:"reached"`
	} `json:"home"`
	Hosts []struct {
		Host struct {
			ID        string   `json:"id"`
			Label     string   `json:"label"`
			Endpoints []string `json:"endpoints"`
			Icon      string   `json:"icon,omitempty"`
			Source    string   `json:"source,omitempty"`
			AddedFrom string   `json:"added_from,omitempty"`
			UpdatedAt string   `json:"updated_at,omitempty"`
		} `json:"host"`
		From string `json:"from"`
		Held bool   `json:"held"`
	} `json:"hosts"`
	Warnings []string `json:"warnings"`
}

// hostSummary is one saved host as the tool reports it.
type hostSummary struct {
	Label     string   `json:"label"`
	ID        string   `json:"id,omitempty"`
	Endpoints []string `json:"endpoints"`
	From      string   `json:"from,omitempty"`
	Source    string   `json:"source,omitempty"`
	AddedFrom string   `json:"added_from,omitempty"`
	Held      bool     `json:"held,omitempty"`
}

// savedHosts runs rex hosts --json. The hosts list is the caller's, kept by
// their home server, so it ignores any server override by design.
func (s *Server) savedHosts(ctx context.Context) (*hostsDoc, error) {
	var doc hostsDoc
	if err := s.rex.RunJSON(ctx, &doc, "hosts", "--json"); err != nil {
		return nil, err
	}
	return &doc, nil
}

// hostLabels returns the saved host labels, cached briefly so error paths
// stay cheap. It returns nil when the list cannot be read.
func (s *Server) hostLabels(ctx context.Context) []string {
	s.hostsMu.Lock()
	defer s.hostsMu.Unlock()
	if time.Since(s.hostsAt) < time.Minute {
		return s.hostsCache
	}
	lctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	doc, err := s.savedHosts(lctx)
	if err != nil {
		return nil
	}
	labels := make([]string, 0, len(doc.Hosts))
	for _, h := range doc.Hosts {
		labels = append(labels, h.Host.Label)
	}
	sort.Strings(labels)
	s.hostsCache, s.hostsAt = labels, time.Now()
	return labels
}

// hostsHint explains an unreachable server in terms of the saved hosts.
func (s *Server) hostsHint(ctx context.Context, server string) string {
	labels := s.hostLabels(ctx)
	known := false
	for _, l := range labels {
		if strings.EqualFold(l, server) {
			known = true
		}
	}
	switch {
	case known:
		return fmt.Sprintf("%q is a saved host but did not answer; check it with rex_hosts action=check labels=[%q]", server, server)
	case len(labels) == 0:
		return fmt.Sprintf("%q is not a saved host label (none are saved) and no Rex server answered at that address. Save one with the rex CLI: rex hosts add LABEL ENDPOINT", server)
	default:
		return fmt.Sprintf("%q is not a saved host label (saved: %s) and no Rex server answered at that address. Pick a label from rex_hosts", server, strings.Join(labels, ", "))
	}
}

type hostsIn struct {
	Action string   `json:"action,omitempty" jsonschema:"list (default) the saved hosts; check tries to reach them and reports reachable, not reachable from here, or down"`
	Labels []string `json:"labels,omitempty" jsonschema:"For check: only these host labels (case-insensitive). Default: every host."`
	Server string   `json:"server,omitempty" jsonschema:"Accepted for symmetry with the other tools and ignored: the hosts list is yours, kept by your home server, and is the same whichever host a call goes to"`
}

func (s *Server) registerHosts() {
	schema := schemaFor[hostsIn](func(sc *jsonschema.Schema) {
		enum(sc, "action", "list", "check")
		dflt(sc, "action", "list")
	})
	addTool(s, &mcp.Tool{
		Name:        "rex_hosts",
		Title:       "List saved remote Rex hosts",
		Description: "List the saved hosts: other Rex servers the user connects to by label (rex hosts), with their endpoints and where each came from, or check which of them can be reached from this machine. Pass a label as server to any other tool to act on that host. A remote call inherits nothing from the caller's own session or pane: name the session and block explicitly, or create a session there with rex_session action=create server=<label>.",
		Annotations: readOnly,
		InputSchema: schema,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in hostsIn) (*mcp.CallToolResult, any, error) {
		switch in.Action {
		case "list", "":
			doc, err := s.savedHosts(ctx)
			if err != nil {
				return nil, nil, toolErr(err)
			}
			hosts := make([]hostSummary, 0, len(doc.Hosts))
			labels := make([]string, 0, len(doc.Hosts))
			for _, h := range doc.Hosts {
				hosts = append(hosts, hostSummary{Label: h.Host.Label, ID: h.Host.ID, Endpoints: h.Host.Endpoints, From: h.From, Source: h.Host.Source, AddedFrom: h.Host.AddedFrom, Held: h.Held})
				labels = append(labels, h.Host.Label)
			}
			s.hostsMu.Lock()
			sort.Strings(labels)
			s.hostsCache, s.hostsAt = labels, time.Now()
			s.hostsMu.Unlock()
			out := map[string]any{"home": doc.Home, "hosts": hosts, "warnings": doc.Warnings}
			if len(hosts) == 0 {
				out["hint"] = "No hosts are saved. The user adds one with the rex CLI: rex hosts add LABEL ENDPOINT (an address another machine can reach, such as a Tailscale name or host:port). Tools without server act on the default server."
			} else {
				out["hint"] = "Pass server=<label> to any tool to act on that host. Nothing from this session or pane applies there: find sessions with rex_inspect what=sessions server=<label>, or create one with rex_session action=create server=<label> cwd=<path on that machine>. Use rex_hosts action=check before a long task if reachability is in doubt."
			}
			return jsonResult(out), nil, nil
		case "check":
			args := append([]string{"hosts", "check"}, in.Labels...)
			args = append(args, "--json")
			raw, err := s.rex.Run(ctx, args...)
			if err != nil {
				return nil, nil, toolErr(err)
			}
			var v struct {
				Hosts []map[string]any `json:"hosts"`
			}
			if json.Unmarshal(raw, &v) != nil {
				return jsonResult(rawOrText(raw)), nil, nil
			}
			reachable := []string{}
			for _, h := range v.Hosts {
				if h["status"] == "reachable" {
					if l, _ := h["label"].(string); l != "" {
						reachable = append(reachable, l)
					}
				}
			}
			return jsonResult(map[string]any{"hosts": v.Hosts, "reachable": reachable, "hint": "status is reachable, not reachable from here, or down; detail says why. Only reachable hosts accept tool calls right now."}), nil, nil
		}
		return nil, nil, fmt.Errorf("unknown action %q", in.Action)
	})
}
