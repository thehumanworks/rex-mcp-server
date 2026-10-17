// Package server builds the Rex MCP server: tools, resources, and prompts
// that let agents drive Rex through the rex command-line tool.
package server

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	codemode "github.com/thehumanworks/codemode-go"
	"github.com/thehumanworks/codemode-go/mcptool"

	"github.com/thehumanworks/rex-mcp-server/internal/events"
	"github.com/thehumanworks/rex-mcp-server/internal/rexcli"
)

//go:embed instructions.md
var instructions string

// DefaultDocsBase is where the Rex documentation lives.
const DefaultDocsBase = "https://www.superlogical.com/rex/docs"

// Config configures a Server.
type Config struct {
	// Rex runs rex commands. Required.
	Rex *rexcli.Client
	// Session and Block are the caller's location, normally from REX_SESSION
	// and REX_BLOCK. Tools use them when a call names no target.
	Session string
	Block   string
	// Version is reported to clients.
	Version string
	// DocsBase overrides the documentation URL.
	DocsBase string
	// CodeMode is "on" (default: rex_code beside the other tools), "only"
	// (rex_code alone; scripts reach the other tools), or "off".
	CodeMode string
	Logger   *slog.Logger
}

// Server is the Rex MCP server.
type Server struct {
	cfg  Config
	mcp  *mcp.Server
	rex  *rexcli.Client
	hub  *events.Hub
	log  *slog.Logger
	docs string

	subMu sync.Mutex
	subs  map[string]func() // subscribed resource URI -> unpin

	code  *mcptool.Registry // every tool registers through it, for code mode
	catMu sync.Mutex
	cats  map[string]*apiCatalog // API and block methods per server override

	watchMu   sync.Mutex
	watches   map[string]*watch // resumable waits by id
	watchSeq  int
	stop      chan struct{} // closed by Close
	closeOnce sync.Once
}

// New builds the server and registers every tool, resource, and prompt.
func New(cfg Config) *Server {
	if cfg.Rex == nil {
		cfg.Rex = &rexcli.Client{}
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if cfg.Version == "" {
		cfg.Version = "dev"
	}
	if cfg.DocsBase == "" {
		cfg.DocsBase = DefaultDocsBase
	}
	if cfg.CodeMode == "" {
		cfg.CodeMode = CodeModeOn
	}
	if !ValidCodeMode(cfg.CodeMode) {
		panic("unknown code mode " + cfg.CodeMode)
	}
	s := &Server{cfg: cfg, rex: cfg.Rex, log: cfg.Logger, docs: strings.TrimRight(cfg.DocsBase, "/"), subs: map[string]func(){}, watches: map[string]*watch{}, stop: make(chan struct{})}
	s.hub = events.New(s.startEvents, events.Options{Logger: cfg.Logger})
	s.hub.OnEvent = s.onEvent
	go s.reapWatches(s.stop)

	s.mcp = mcp.NewServer(&mcp.Implementation{
		Name:        "rex",
		Title:       "Rex",
		Description: "Control Rex, the terminal multiplexer: sessions, tabs, panes, terminals, connected apps, and the server API.",
		Version:     cfg.Version,
		WebsiteURL:  "https://www.superlogical.com/rex",
	}, &mcp.ServerOptions{
		Instructions:       s.instructions(),
		Logger:             cfg.Logger,
		SubscribeHandler:   s.subscribe,
		UnsubscribeHandler: s.unsubscribe,
	})
	s.code = s.newCodeRegistry()
	s.registerTools()
	s.code.Register() // adds rex_code and rex://code/types; no-op when off
	if cfg.CodeMode != CodeModeOff {
		go codemode.Warm()
	}
	s.registerResources()
	s.registerPrompts()
	return s
}

// MCP returns the underlying SDK server, for custom transports.
func (s *Server) MCP() *mcp.Server { return s.mcp }

// Run serves one transport until it closes.
func (s *Server) Run(ctx context.Context, t mcp.Transport) error {
	defer s.Close()
	return s.mcp.Run(ctx, t)
}

// Close stops background event streams and watches.
func (s *Server) Close() {
	s.closeOnce.Do(func() {
		close(s.stop)
		s.closeWatches()
		s.hub.Close()
	})
}

func (s *Server) instructions() string {
	loc := "REX_SESSION and REX_BLOCK are not set for this server, so there is no default location. Pass session and block explicitly, or call rex_whoami and rex_inspect to find them."
	if s.cfg.Session != "" {
		loc = fmt.Sprintf("This server runs inside Rex session %s", s.cfg.Session)
		if s.cfg.Block != "" {
			loc += fmt.Sprintf(" in pane %s", s.cfg.Block)
		}
		loc += ". Tools default to that session and pane when no target is given. Never send input to that pane: it is where the agent itself runs."
	}
	var code string
	switch s.cfg.CodeMode {
	case CodeModeOn:
		code = "## Scripting\n\n`rex_code` runs JavaScript that calls these same tools as `rex.<name>(args)` (for example `rex.capture`, `rex.run`) with `await`, and discovers more with `await search(\"...\")` and `await describe(\"api.session.view\")`. Prefer it when a task needs several calls: inspect then act, loop over panes, wait and verify. Single actions can use the tools directly."
	case CodeModeOnly:
		code = "## Scripting\n\nEverything happens through `rex_code`: it runs JavaScript in which the Rex tools are async methods on `rex` (`await rex.inspect({})`, `await rex.run({argv: [\"ls\"]})`). Start by calling `await describe(\"rex\")` to see the tool signatures, or `await search(\"what you need\")` to find a tool or server API method, then write the script that does the work and returns a summary. Tool names in the text below (rex_inspect, rex_run, ...) are the methods rex.inspect, rex.run, and so on."
	}
	out := strings.ReplaceAll(instructions, "{{LOCATION}}", loc)
	return strings.ReplaceAll(out, "{{CODEMODE}}", code)
}

// cli returns the rex client for an optional server override.
func (s *Server) cli(server string) *rexcli.Client { return s.rex.With(server) }

// sessionOr returns the session selector or the caller's default.
func (s *Server) sessionOr(v string) string {
	if v != "" {
		return v
	}
	return s.cfg.Session
}

// blockOr returns the block selector or the caller's default.
func (s *Server) blockOr(v string) string {
	if v != "" {
		return v
	}
	return s.cfg.Block
}

func flag(name, value string) []string {
	if value == "" {
		return nil
	}
	return []string{name, value}
}

// scopeArgs builds -s/-w flags with defaults applied.
func (s *Server) scopeArgs(session, window string) []string {
	var a []string
	a = append(a, flag("-s", s.sessionOr(session))...)
	a = append(a, flag("-w", window)...)
	return a
}

// --- results -------------------------------------------------------------

func jsonResult(v any) *mcp.CallToolResult {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		b = []byte(fmt.Sprintf("%v", v))
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(b)}}, StructuredContent: v}
}

func textResult(text string, structured any) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}, StructuredContent: structured}
}

// toolErr turns a rex failure into a tool error with a usable message.
func toolErr(err error) error {
	var re *rexcli.Error
	if errors.As(err, &re) {
		msg := re.Message
		if re.IsNotFound() {
			msg += ". Check the target with rex_inspect or rex_whoami; labels and ID suffixes can be ambiguous, full IDs are safest."
		}
		if strings.Contains(re.Message, "unknown flag") || strings.Contains(re.Message, "unknown command") {
			msg += ". The installed rex may be older or newer than this server expects."
		}
		return errors.New(msg)
	}
	return err
}

// rawOrText returns JSON when the bytes parse, else the trimmed text.
func rawOrText(b []byte) any {
	t := strings.TrimSpace(string(b))
	if t == "" {
		return nil
	}
	var v any
	if json.Unmarshal([]byte(t), &v) == nil {
		return v
	}
	return t
}

func parseDuration(v string, def time.Duration) (time.Duration, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return def, nil
	}
	if n, err := strconv.Atoi(v); err == nil {
		return time.Duration(n) * time.Second, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("invalid duration %q: use forms like 30s, 2m, or a number of seconds", v)
	}
	return d, nil
}

func marshalArgs(args map[string]any) string {
	if len(args) == 0 {
		return ""
	}
	b, _ := json.Marshal(args)
	return string(b)
}

func truncateBytes(s string, max int) (string, bool) {
	if max <= 0 || len(s) <= max {
		return s, false
	}
	// Keep the head and tail: the tail is where prompts and errors are.
	head := max / 3
	tail := max - head
	return s[:head] + fmt.Sprintf("\n… [%d bytes omitted] …\n", len(s)-max) + s[len(s)-tail:], true
}

// --- schemas -------------------------------------------------------------

// schemaFor derives a schema from T and lets patch adjust it.
func schemaFor[T any](patch func(s *jsonschema.Schema)) *jsonschema.Schema {
	s, err := jsonschema.For[T](nil)
	if err != nil {
		panic(err)
	}
	if patch != nil {
		patch(s)
	}
	return s
}

func enum(s *jsonschema.Schema, prop string, vals ...string) {
	p, ok := s.Properties[prop]
	if !ok {
		panic("no property " + prop)
	}
	for _, v := range vals {
		p.Enum = append(p.Enum, v)
	}
}

func dflt(s *jsonschema.Schema, prop string, v any) {
	p, ok := s.Properties[prop]
	if !ok {
		panic("no property " + prop)
	}
	b, _ := json.Marshal(v)
	p.Default = b
}

func ptr[T any](v T) *T { return &v }

// EnvLocation reads the caller's Rex location from the environment.
func EnvLocation() (session, block string) {
	return os.Getenv("REX_SESSION"), os.Getenv("REX_BLOCK")
}
