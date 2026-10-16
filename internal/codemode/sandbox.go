// Package codemode runs agent-written JavaScript in a QuickJS sandbox
// (compiled to WebAssembly, executed by wazero) and bridges its calls to
// host functions. It also carries the discovery helpers code mode relies
// on: ranked search over a tool catalogue and TypeScript declarations
// generated from JSON Schema.
//
// The design follows the code mode pattern used by Cloudflare's
// @cloudflare/codemode and pi's codemode tool: the model sees one tool that
// takes a script, the script calls tools as async functions on a namespace
// object, discovers further tools with search() and describe(), and only
// its return value and console output reach the model.
package codemode

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/fastschema/qjs"
)

//go:embed prelude.js
var preludeSource string

// HostFunc handles one call from a script. args is the JSON the script
// passed (an object for tools, an array of positional arguments for
// globals). The returned JSON becomes the resolved value; an error rejects.
type HostFunc func(ctx context.Context, args json.RawMessage) (json.RawMessage, error)

// Tool is one method of the script's namespace object.
type Tool struct {
	// Name is the host name, for example rex_capture. Also callable as is.
	Name string
	// JSName is the identifier scripts use, for example capture.
	JSName string
	Call   HostFunc
}

// Options bound one script run.
type Options struct {
	// Namespace is the global object holding the tools. Default "tools".
	Namespace string
	// Timeout is the wall-clock limit for the whole script. Default 60s.
	Timeout time.Duration
	// MemoryLimit caps the VM heap in bytes. Default 64 MiB.
	MemoryLimit int
	// MaxCalls caps host calls per script. Default 200.
	MaxCalls int
	// MaxConcurrency caps host calls in flight. Default 8.
	MaxConcurrency int
	// MaxLogChars caps captured console output. Default 64 KiB.
	MaxLogChars int
}

func (o Options) withDefaults() Options {
	if o.Namespace == "" {
		o.Namespace = "tools"
	}
	if o.Timeout <= 0 {
		o.Timeout = 60 * time.Second
	}
	if o.MemoryLimit <= 0 {
		o.MemoryLimit = 64 << 20
	}
	if o.MaxCalls <= 0 {
		o.MaxCalls = 200
	}
	if o.MaxConcurrency <= 0 {
		o.MaxConcurrency = 8
	}
	if o.MaxLogChars <= 0 {
		o.MaxLogChars = 64 << 10
	}
	return o
}

// Output is what a finished script produced.
type Output struct {
	// Result is the JSON of the script's return value; "null" when none.
	Result json.RawMessage
	Logs   []string
	// Calls counts host calls the script made, including failed ones.
	Calls   int
	Elapsed time.Duration
}

// ScriptError is a failure inside the script: a thrown value, a syntax
// error, a stall, or running out of memory. Logs hold what the script
// printed before failing.
type ScriptError struct {
	Message string
	Logs    []string
	Calls   int
	Elapsed time.Duration
}

func (e *ScriptError) Error() string { return e.Message }

// ErrTimeout is returned when the script exceeds its wall-clock limit.
var ErrTimeout = errors.New("script timed out")

// TimeoutError wraps ErrTimeout with what the script had produced.
type TimeoutError struct {
	Timeout time.Duration
	Logs    []string
	Calls   int
}

func (e *TimeoutError) Error() string {
	return fmt.Sprintf("script timed out after %s; tool calls still running were cancelled", e.Timeout)
}
func (e *TimeoutError) Unwrap() error { return ErrTimeout }

var warmOnce sync.Once

// Warm compiles the QuickJS module so the first script does not pay for it.
//
// qjs compiles the module once per process and bakes CloseOnContextDone into
// that compilation, so every qjs.New in this package passes the flag: a
// runtime created without it would silently disable the hard timeout for all
// later scripts.
func Warm() {
	warmOnce.Do(func() {
		rt, err := qjs.New(qjs.Option{Context: context.Background(), CloseOnContextDone: true, MemoryLimit: 16 << 20})
		if err == nil {
			rt.Close()
		}
	})
}

type hostResult struct {
	ID      int     `json:"id"`
	OK      bool    `json:"ok"`
	Payload *string `json:"payload,omitempty"`
	Error   string  `json:"error,omitempty"`
}

// Run executes code as the body of an async function. tools become methods
// of the namespace object; globals become top-level async functions taking
// positional arguments.
func Run(ctx context.Context, code string, tools []Tool, globals map[string]HostFunc, opts Options) (out Output, err error) {
	opts = opts.withDefaults()
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()

	rt, err := qjs.New(qjs.Option{
		Context:            ctx,
		CloseOnContextDone: true,
		MemoryLimit:        opts.MemoryLimit,
		MaxStackSize:       1 << 20,
	})
	if err != nil {
		return out, fmt.Errorf("start sandbox: %w", err)
	}
	// Close panics when the module was already torn down by the deadline.
	defer func() {
		defer func() { _ = recover() }()
		rt.Close()
	}()
	c := rt.Context()

	toolsByName := map[string]HostFunc{}
	toolList := make([]map[string]string, 0, len(tools))
	for _, t := range tools {
		toolsByName[t.Name] = t.Call
		toolList = append(toolList, map[string]string{"name": t.Name, "jsName": t.JSName})
	}
	globalNames := make([]string, 0, len(globals))
	for name := range globals {
		globalNames = append(globalNames, name)
	}

	results := make(chan hostResult, 256)
	sem := make(chan struct{}, opts.MaxConcurrency)
	var wg sync.WaitGroup
	var mu sync.Mutex
	calls := 0

	c.SetFunc("__host_call", func(this *qjs.This) (*qjs.Value, error) {
		a := this.Args()
		if len(a) < 4 {
			return nil, fmt.Errorf("bad host call")
		}
		id, kind, name, args := int(a[0].Int32()), a[1].String(), a[2].String(), a[3].String()
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n > opts.MaxCalls {
			results <- hostResult{ID: id, Error: fmt.Sprintf("too many host calls: limit is %d per script", opts.MaxCalls)}
			return this.Context().NewUndefined(), nil
		}
		var fn HostFunc
		switch kind {
		case "tool":
			fn = toolsByName[name]
		case "global":
			fn = globals[name]
		}
		if fn == nil {
			results <- hostResult{ID: id, Error: fmt.Sprintf("unknown %s %q", kind, name)}
			return this.Context().NewUndefined(), nil
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				results <- hostResult{ID: id, Error: "cancelled: " + ctx.Err().Error()}
				return
			}
			res, err := fn(ctx, json.RawMessage(args))
			if err != nil {
				results <- hostResult{ID: id, Error: err.Error()}
				return
			}
			s := string(res)
			if strings.TrimSpace(s) == "" {
				s = "null"
			}
			results <- hostResult{ID: id, OK: true, Payload: &s}
		}()
		return this.Context().NewUndefined(), nil
	})
	c.SetFunc("__host_wait", func(this *qjs.This) (*qjs.Value, error) {
		select {
		case r := <-results:
			b, _ := json.Marshal(r)
			return this.Context().NewString(string(b)), nil
		case <-ctx.Done():
			return nil, fmt.Errorf("deadline exceeded while waiting for tool calls")
		}
	})

	toolsJSON, _ := json.Marshal(toolList)
	globalsJSON, _ := json.Marshal(globalNames)
	readLogs := func() []string {
		var logs []string
		func() {
			defer func() { _ = recover() }()
			fn := c.Global().GetPropertyStr("__flushLogs")
			defer fn.Free()
			v, err := c.Invoke(fn, c.Global())
			if err != nil {
				return
			}
			v.Free()
			lv := c.Global().GetPropertyStr("__logsJson")
			defer lv.Free()
			if lv.IsString() {
				_ = json.Unmarshal([]byte(lv.String()), &logs)
			}
		}()
		return logs
	}

	var resultJSON string
	func() {
		defer func() {
			if r := recover(); r != nil {
				if ctx.Err() != nil {
					err = &TimeoutError{Timeout: opts.Timeout}
				} else {
					err = fmt.Errorf("sandbox crashed: %v", r)
				}
			}
		}()
		pre, e := c.Eval("codemode-prelude.js", qjs.Code(preludeSource))
		if e != nil {
			err = fmt.Errorf("prelude: %w", e)
			return
		}
		defer pre.Free()
		args := []*qjs.Value{c.NewString(opts.Namespace), c.NewString(string(toolsJSON)), c.NewString(string(globalsJSON)), c.NewInt32(int32(opts.MaxLogChars))}
		for _, a := range args {
			defer a.Free()
		}
		r, e := c.Invoke(pre, c.Global(), args...)
		if e != nil {
			err = fmt.Errorf("prelude: %w", e)
			return
		}
		r.Free()

		wrapped := "await __drive((async () => {\n" + code + "\n})())"
		v, e := c.Eval("script.js", qjs.Code(wrapped), qjs.FlagAsync())
		if e != nil {
			if ctx.Err() != nil {
				err = &TimeoutError{Timeout: opts.Timeout}
				return
			}
			err = &ScriptError{Message: cleanJSError(e.Error())}
			return
		}
		v.Free()
		// The prelude stores the JSON of the return value on a global; a
		// value read straight from the eval result can be freed too early.
		rv := c.Global().GetPropertyStr("__result")
		defer rv.Free()
		resultJSON = "null"
		if rv.IsString() {
			if s := rv.String(); s != "" {
				resultJSON = s
			}
		}
	}()

	elapsed := time.Since(start)
	mu.Lock()
	n := calls
	mu.Unlock()
	logs := []string{}
	if ctx.Err() == nil {
		logs = readLogs()
	}
	cancel()
	wg.Wait()

	switch e := err.(type) {
	case nil:
		return Output{Result: json.RawMessage(resultJSON), Logs: logs, Calls: n, Elapsed: elapsed}, nil
	case *ScriptError:
		e.Logs, e.Calls, e.Elapsed = logs, n, elapsed
		return out, e
	case *TimeoutError:
		e.Calls = n
		return out, e
	default:
		return out, err
	}
}

// cleanJSError drops the prelude's frames from a stack trace.
func cleanJSError(msg string) string {
	var keep []string
	for _, line := range strings.Split(msg, "\n") {
		if strings.Contains(line, "codemode-prelude.js") {
			continue
		}
		keep = append(keep, line)
	}
	return strings.TrimRight(strings.Join(keep, "\n"), "\n")
}
