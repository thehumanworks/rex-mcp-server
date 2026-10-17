// Package rexcli runs the rex command-line tool and returns its output.
//
// The MCP server does not speak the Rex server's socket protocol. It drives
// the installed rex binary, which handles server discovery, hosts, Tailscale,
// autostart, and target resolution. When a native Go client for Rex becomes
// available, this package is the only one that needs to change.
package rexcli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"time"
)

// Client runs rex commands against one server.
type Client struct {
	// Bin is the rex executable. Empty means "rex" found on PATH.
	Bin string
	// Server is passed as --server when set. It is a host label or address.
	Server string
	// Timeout is passed as --timeout. Zero keeps rex's default (10s).
	Timeout time.Duration
	// ExecTimeout bounds a whole non-streaming command. Zero means 60s. A
	// negative value removes the bound: the command runs until it exits or
	// ctx ends, which is what callers of rex wait without --for need.
	ExecTimeout time.Duration
	// Env is appended to the process environment.
	Env []string
	// StripEnv names variables removed from the process environment, after
	// Env is appended. Rex reads REX_SESSION and REX_BLOCK as defaults, so a
	// client for another server strips them: they belong to the local one.
	StripEnv []string
	// Logger receives one debug line per command. Nil disables logging.
	Logger *slog.Logger
}

// Error is a failed rex command.
type Error struct {
	Args     []string
	ExitCode int
	Stdout   string
	Stderr   string
	// Message is the text after "Error: " on the first such line of stderr,
	// or the whole trimmed stderr when there is no such line.
	Message string
	// Err is the context error when the command ended because its context
	// was cancelled or its deadline passed, so errors.Is works on it.
	Err error
}

// Unwrap returns the context error behind a cancelled or timed-out command.
func (e *Error) Unwrap() error { return e.Err }

func (e *Error) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("rex %s: %s (exit %d)", strings.Join(e.Args, " "), e.Message, e.ExitCode)
	}
	return fmt.Sprintf("rex %s: exit %d", strings.Join(e.Args, " "), e.ExitCode)
}

// IsNotFound reports whether the error says a target was not found.
func (e *Error) IsNotFound() bool {
	return strings.Contains(e.Message, "not found")
}

// IsTimeout reports whether rex gave up waiting (rex wait --for).
func (e *Error) IsTimeout() bool {
	return strings.Contains(e.Message, "timed out")
}

// With returns a copy of the client that talks to another server.
// An empty label returns the client unchanged.
func (c *Client) With(server string) *Client {
	if server == "" || server == c.Server {
		return c
	}
	cp := *c
	cp.Server = server
	return &cp
}

// WithoutEnv returns a copy of the client whose commands do not see the
// named environment variables.
func (c *Client) WithoutEnv(names ...string) *Client {
	cp := *c
	cp.StripEnv = append(append([]string{}, c.StripEnv...), names...)
	return &cp
}

func (c *Client) bin() string {
	if c.Bin != "" {
		return c.Bin
	}
	return "rex"
}

func (c *Client) globalArgs() []string {
	args := []string{"--color=never"}
	if c.Server != "" {
		args = append(args, "--server", c.Server)
	}
	if c.Timeout > 0 {
		args = append(args, "--timeout", c.Timeout.String())
	}
	return args
}

// Command builds an exec.Cmd for rex with the client's global flags.
func (c *Client) Command(ctx context.Context, args ...string) *exec.Cmd {
	full := append(c.globalArgs(), args...)
	cmd := exec.CommandContext(ctx, c.bin(), full...)
	cmd.Env = c.environ()
	cmd.WaitDelay = 2 * time.Second
	return cmd
}

// environ is the process environment plus Env, minus StripEnv.
func (c *Client) environ() []string {
	env := append(os.Environ(), c.Env...)
	if len(c.StripEnv) == 0 {
		return env
	}
	out := make([]string, 0, len(env))
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		stripped := false
		for _, s := range c.StripEnv {
			if name == s {
				stripped = true
				break
			}
		}
		if !stripped {
			out = append(out, kv)
		}
	}
	return out
}

// Run runs rex and returns its stdout. A nonzero exit returns stdout together
// with an *Error so callers can read partial output.
func (c *Client) Run(ctx context.Context, args ...string) ([]byte, error) {
	return c.RunInput(ctx, nil, args...)
}

// RunInput is Run with data on standard input.
func (c *Client) RunInput(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
	timeout := c.ExecTimeout
	if timeout == 0 {
		timeout = 60 * time.Second
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	cmd := c.Command(ctx, args...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	start := time.Now()
	err := cmd.Run()
	if c.Logger != nil {
		c.Logger.Debug("rex", "args", args, "exit", cmd.ProcessState.ExitCode(), "ms", time.Since(start).Milliseconds(), "stderr", truncate(stderr.String(), 200))
	}
	if err == nil {
		return stdout.Bytes(), nil
	}
	if ctx.Err() != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return stdout.Bytes(), &Error{Args: args, ExitCode: -1, Stdout: stdout.String(), Stderr: stderr.String(), Message: fmt.Sprintf("command did not finish within %s", timeout), Err: ctx.Err()}
	}
	if ctx.Err() != nil {
		return stdout.Bytes(), &Error{Args: args, ExitCode: -1, Stdout: stdout.String(), Stderr: stderr.String(), Message: "cancelled: " + ctx.Err().Error(), Err: ctx.Err()}
	}
	code := -1
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		code = exitErr.ExitCode()
	} else {
		return stdout.Bytes(), &Error{Args: args, ExitCode: code, Stdout: stdout.String(), Stderr: stderr.String(), Message: err.Error()}
	}
	return stdout.Bytes(), &Error{Args: args, ExitCode: code, Stdout: stdout.String(), Stderr: stderr.String(), Message: ParseMessage(stderr.String())}
}

// RunJSON runs rex and decodes its stdout into out.
func (c *Client) RunJSON(ctx context.Context, out any, args ...string) error {
	stdout, err := c.Run(ctx, args...)
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(stdout)) == 0 {
		return nil
	}
	if err := json.Unmarshal(stdout, out); err != nil {
		return fmt.Errorf("rex %s: decode output: %w (output: %s)", strings.Join(args, " "), err, truncate(string(stdout), 300))
	}
	return nil
}

// Stream is a long-running rex command whose stdout is read line by line.
type Stream struct {
	Stdout io.ReadCloser
	cmd    *exec.Cmd
	stderr *bytes.Buffer
	cancel context.CancelFunc
}

// Start launches a streaming rex command such as "events --json". The caller
// reads Stdout and calls Close when done.
func (c *Client) Start(ctx context.Context, args ...string) (*Stream, error) {
	ctx, cancel := context.WithCancel(ctx)
	cmd := c.Command(ctx, args...)
	stderr := &bytes.Buffer{}
	cmd.Stderr = stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, err
	}
	if c.Logger != nil {
		c.Logger.Debug("rex stream started", "args", args, "pid", cmd.Process.Pid)
	}
	return &Stream{Stdout: stdout, cmd: cmd, stderr: stderr, cancel: cancel}, nil
}

// Wait waits for the process to end and returns an *Error for a failure.
func (s *Stream) Wait() error {
	err := s.cmd.Wait()
	if err == nil {
		return nil
	}
	code := -1
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		code = exitErr.ExitCode()
	}
	return &Error{Args: s.cmd.Args[1:], ExitCode: code, Stderr: s.stderr.String(), Message: ParseMessage(s.stderr.String())}
}

// Close stops the process.
func (s *Stream) Close() error {
	s.cancel()
	return nil
}

// ParseMessage extracts the message rex prints after "Error: ".
func ParseMessage(stderr string) string {
	for _, line := range strings.Split(stderr, "\n") {
		line = strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(line, "Error: "); ok {
			return rest
		}
	}
	return strings.TrimSpace(stderr)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
