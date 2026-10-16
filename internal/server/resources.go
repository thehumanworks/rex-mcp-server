package server

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/thehumanworks/rex-mcp-server/internal/events"
)

// Resource URIs.
const (
	uriSkill    = "rex://skill"
	uriAPI      = "rex://api"
	uriDocs     = "rex://docs"
	uriSessions = "rex://sessions"
)

func (s *Server) registerResources() {
	s.mcp.AddResource(&mcp.Resource{
		URI: uriSkill, Name: "rex-skill", Title: "Rex agent guide", MIMEType: "text/markdown",
		Description: "The full guide Rex gives agents (rex skill show): terminology, targeting, common requests, controlling apps, discovering advanced features.",
	}, s.readSkill)
	s.mcp.AddResource(&mcp.Resource{
		URI: uriAPI, Name: "rex-api", Title: "Rex API catalogue", MIMEType: "application/json",
		Description: "The connected server's complete API help document: every method and block method with input and output schemas, examples, and validation notes. Large; prefer rex://api/{method}.",
	}, s.readAPI)
	s.mcp.AddResourceTemplate(&mcp.ResourceTemplate{
		URITemplate: "rex://api/{method}", Name: "rex-api-method", Title: "Rex API method", MIMEType: "application/json",
		Description: "One API method's description, schemas, examples, and validation rules, e.g. rex://api/session.new_split.",
	}, s.readAPI)
	s.mcp.AddResource(&mcp.Resource{
		URI: uriDocs, Name: "rex-docs", Title: "Rex documentation index", MIMEType: "text/markdown",
		Description: "Index of the Rex documentation (llms.txt). Read a page with rex://docs/{path}, e.g. rex://docs/customize/actions.",
	}, s.readDocs)
	s.mcp.AddResourceTemplate(&mcp.ResourceTemplate{
		URITemplate: "rex://docs/{+path}", Name: "rex-docs-page", Title: "Rex documentation page", MIMEType: "text/markdown",
		Description: "A documentation page as Markdown, by its path under /rex/docs, e.g. automate/lua-events or customize/key-modes.",
	}, s.readDocs)
	s.mcp.AddResource(&mcp.Resource{
		URI: uriSessions, Name: "rex-sessions", Title: "Rex sessions", MIMEType: "application/json",
		Description: "Live list of sessions on the connected server. Subscribable.",
	}, s.readSessions)
	s.mcp.AddResourceTemplate(&mcp.ResourceTemplate{
		URITemplate: "rex://session/{+id}", Name: "rex-session", Title: "Rex session layout", MIMEType: "application/json",
		Description: "Live layout of one session: tabs, panes, focus. The id is the session ID with or without the session: prefix, or a label. Subscribable.",
	}, s.readSessionOrScreen)
	s.mcp.AddResourceTemplate(&mcp.ResourceTemplate{
		URITemplate: "rex://session/{+id}/block/{+block}/screen", Name: "rex-screen", Title: "Rex pane screen", MIMEType: "text/plain",
		Description: "Current screen text of one pane. Subscribable; updates follow the pane's process and program status changes.",
	}, s.readSessionOrScreen)
}

func textContents(uri, mime, text string) *mcp.ReadResourceResult {
	return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: uri, MIMEType: mime, Text: text}}}
}

func (s *Server) readSkill(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	raw, err := s.rex.Run(ctx, "skill", "show")
	if err != nil {
		return nil, toolErr(err)
	}
	return textContents(req.Params.URI, "text/markdown", string(raw)), nil
}

func (s *Server) readAPI(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	u := req.Params.URI
	rest := strings.TrimPrefix(u, uriAPI)
	rest = strings.Trim(rest, "/")
	var raw []byte
	var err error
	if rest == "" {
		raw, err = s.rex.Run(ctx, "api", "list", "--json")
	} else {
		raw, err = s.rex.Run(ctx, "api", "describe", rest, "--json")
	}
	if err != nil {
		if rest != "" {
			return nil, mcp.ResourceNotFoundError(u)
		}
		return nil, toolErr(err)
	}
	return textContents(u, "application/json", string(raw)), nil
}

func (s *Server) readDocs(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	u := req.Params.URI
	rest := strings.Trim(strings.TrimPrefix(u, uriDocs), "/")
	target := s.docs + "/llms.txt"
	if rest != "" {
		if strings.Contains(rest, "..") {
			return nil, mcp.ResourceNotFoundError(u)
		}
		if !strings.HasSuffix(rest, ".md") && !strings.HasSuffix(rest, ".txt") && !strings.HasSuffix(rest, ".json") {
			rest += ".md"
		}
		target = s.docs + "/" + rest
	}
	if _, err := url.Parse(target); err != nil {
		return nil, mcp.ResourceNotFoundError(u)
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	hreq, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	hreq.Header.Set("Accept", "text/markdown, text/plain;q=0.9, */*;q=0.1")
	hreq.Header.Set("User-Agent", "rex-mcp-server/"+s.cfg.Version)
	resp, err := http.DefaultClient.Do(hreq)
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", target, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, mcp.ResourceNotFoundError(u)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch %s: HTTP %d", target, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	return textContents(u, "text/markdown", string(body)), nil
}

func (s *Server) readSessions(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	raw, err := s.rex.Run(ctx, "ls", "--json")
	if err != nil {
		return nil, toolErr(err)
	}
	return textContents(req.Params.URI, "application/json", string(raw)), nil
}

// sessionFromURI parses rex://session/{id}[/block/{block}/screen].
func sessionFromURI(u string) (session, block string, ok bool) {
	rest, found := strings.CutPrefix(u, "rex://session/")
	if !found || rest == "" {
		return "", "", false
	}
	parts := strings.Split(rest, "/")
	session = normalizeID("session", parts[0])
	if len(parts) == 1 {
		return session, "", true
	}
	if len(parts) == 4 && parts[1] == "block" && parts[3] == "screen" {
		return session, normalizeID("block", parts[2]), true
	}
	return "", "", false
}

// normalizeID adds the kind prefix to a bare UUID.
func normalizeID(kind, v string) string {
	v, _ = url.PathUnescape(v)
	if strings.Contains(v, ":") {
		return v
	}
	if len(v) == 36 && strings.Count(v, "-") == 4 {
		return kind + ":" + v
	}
	return v
}

// readSessionOrScreen serves both session templates: the IDs contain a
// colon, so the templates use reserved expansion and overlap.
func (s *Server) readSessionOrScreen(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	session, block, ok := sessionFromURI(req.Params.URI)
	if !ok {
		return nil, mcp.ResourceNotFoundError(req.Params.URI)
	}
	if block != "" {
		return s.readScreen(ctx, req, session, block)
	}
	raw, err := s.rex.Run(ctx, "session", "inspect", session, "--json")
	if err != nil {
		return nil, mcp.ResourceNotFoundError(req.Params.URI)
	}
	return textContents(req.Params.URI, "application/json", string(raw)), nil
}

func (s *Server) readScreen(ctx context.Context, req *mcp.ReadResourceRequest, session, block string) (*mcp.ReadResourceResult, error) {
	raw, err := s.rex.Run(ctx, "capture", "-s", session, "-b", block, "--trim", "--unwrap")
	if err != nil {
		return nil, mcp.ResourceNotFoundError(req.Params.URI)
	}
	return textContents(req.Params.URI, "text/plain", string(raw)), nil
}

// --- subscriptions -------------------------------------------------------

func (s *Server) subscribe(ctx context.Context, req *mcp.SubscribeRequest) error {
	u := req.Params.URI
	var scope events.Scope
	switch {
	case u == uriSessions:
		scope = events.Scope{}
	case strings.HasPrefix(u, "rex://session/"):
		session, _, ok := sessionFromURI(u)
		if !ok {
			return mcp.ResourceNotFoundError(u)
		}
		scope = events.Scope{Session: session}
	default:
		// Static resources never change; accept silently.
		return nil
	}
	unpin, err := s.hub.Pin(ctx, scope)
	if err != nil {
		return err
	}
	s.subMu.Lock()
	if old, ok := s.subs[u]; ok {
		old()
	}
	s.subs[u] = unpin
	s.subMu.Unlock()
	return nil
}

func (s *Server) unsubscribe(ctx context.Context, req *mcp.UnsubscribeRequest) error {
	s.subMu.Lock()
	unpin, ok := s.subs[req.Params.URI]
	delete(s.subs, req.Params.URI)
	s.subMu.Unlock()
	if ok {
		unpin()
	}
	return nil
}

// onEvent turns Rex events into resource update notifications.
func (s *Server) onEvent(scope events.Scope, ev events.Event) {
	s.subMu.Lock()
	n := len(s.subs)
	s.subMu.Unlock()
	if n == 0 {
		return
	}
	sum := events.Flatten(ev.Raw)
	var uris []string
	switch {
	case scope.Session != "":
		sid := scope.Session
		if sum.SessionID != "" {
			sid = sum.SessionID
		}
		uris = append(uris, "rex://session/"+sid)
		if sum.BlockID != "" {
			uris = append(uris, fmt.Sprintf("rex://session/%s/block/%s/screen", sid, sum.BlockID))
		}
	default:
		for _, t := range sum.Types {
			if strings.HasPrefix(t, "session_") {
				uris = append(uris, uriSessions)
				break
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, u := range uris {
		if err := s.mcp.ResourceUpdated(ctx, &mcp.ResourceUpdatedNotificationParams{URI: u}); err != nil {
			s.log.Debug("resource update failed", "uri", u, "err", err)
		}
	}
}
