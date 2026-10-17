// Command rex-mcp is an MCP server that controls Rex through the rex CLI.
//
// It serves stdio by default, for use from Claude Code, Codex, Claude
// Desktop, and other MCP clients. With -http it serves streamable HTTP.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/thehumanworks/rex-mcp-server/internal/rexcli"
	"github.com/thehumanworks/rex-mcp-server/internal/server"
)

// version is set with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	var (
		rexBin     = flag.String("rex", envOr("REX_MCP_REX", "rex"), "path to the rex executable")
		rexServer  = flag.String("server", os.Getenv("REX_MCP_SERVER"), "Rex host label or address to connect to (rex --server)")
		rexTimeout = flag.Duration("rex-timeout", 0, "per-request timeout passed to rex --timeout (0 keeps rex's default)")
		session    = flag.String("session", "", "default session for tools (default: $REX_SESSION)")
		block      = flag.String("block", "", "default pane for tools (default: $REX_BLOCK)")
		httpAddr   = flag.String("http", "", "serve streamable HTTP on this address instead of stdio, e.g. 127.0.0.1:8765")
		logLevel   = flag.String("log-level", envOr("REX_MCP_LOG", "warn"), "log level: debug, info, warn, error")
		codeMode   = flag.String("codemode", envOr("REX_MCP_CODEMODE", "on"), "code mode: on (rex_code plus the other tools), only (rex_code alone), off")
		showVer    = flag.Bool("version", false, "print the version and exit")
	)
	flag.Parse()
	if *showVer {
		fmt.Println("rex-mcp", version)
		return
	}

	if !server.ValidCodeMode(*codeMode) {
		fmt.Fprintf(os.Stderr, "rex-mcp: -codemode must be on, only, or off (got %q)\n", *codeMode)
		os.Exit(2)
	}

	var lvl slog.Level
	if err := lvl.UnmarshalText([]byte(*logLevel)); err != nil {
		lvl = slog.LevelWarn
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: lvl}))

	envSession, envBlock := server.EnvLocation()
	loc := resolveLocation(*rexServer, *session, *block, envSession, envBlock)
	if loc.ignoredEnv {
		logger.Info("ignoring REX_SESSION and REX_BLOCK: they belong to the local server, not to -server", "server", *rexServer)
	}

	cli := &rexcli.Client{Bin: *rexBin, Server: *rexServer, Timeout: *rexTimeout, Logger: logger}
	srv := server.New(server.Config{Rex: cli, Session: loc.session, Block: loc.block, Version: version, CodeMode: *codeMode, Logger: logger})

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if *httpAddr != "" {
		handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv.MCP() }, &mcp.StreamableHTTPOptions{Logger: logger})
		hs := &http.Server{Addr: *httpAddr, Handler: handler, ReadHeaderTimeout: 10 * time.Second}
		go func() {
			<-ctx.Done()
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = hs.Shutdown(shutdownCtx)
			srv.Close()
		}()
		logger.Info("rex-mcp serving HTTP", "addr", *httpAddr, "version", version)
		if err := hs.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Error("http server failed", "err", err)
			os.Exit(1)
		}
		return
	}

	logger.Info("rex-mcp serving stdio", "version", version, "session", *session, "block", *block, "codemode", *codeMode)
	if err := srv.Run(ctx, &mcp.StdioTransport{}); err != nil && ctx.Err() == nil {
		logger.Error("server failed", "err", err)
		os.Exit(1)
	}
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// location is the default session and pane the tools use.
type location struct {
	session, block string
	ignoredEnv     bool // REX_SESSION/REX_BLOCK were present but not used
}

// resolveLocation combines the -session/-block flags with REX_SESSION and
// REX_BLOCK. The variables describe the pane this process runs in, on the
// local server. When -server points the whole MCP server at another host
// they would be wrong there, so neither is inherited: only explicit flags
// apply, each on its own.
func resolveLocation(server, flagSession, flagBlock, envSession, envBlock string) location {
	loc := location{session: flagSession, block: flagBlock}
	if server != "" {
		loc.ignoredEnv = envSession != "" || envBlock != ""
		return loc
	}
	if loc.session == "" {
		loc.session = envSession
	}
	if loc.block == "" {
		loc.block = envBlock
	}
	return loc
}
