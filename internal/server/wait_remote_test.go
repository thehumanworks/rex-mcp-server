package server

import (
	"context"
	"strings"
	"testing"

	"github.com/thehumanworks/rex-mcp-server/internal/rexcli"
)

// These integration regressions cover the seam between the independently
// implemented remote-host routing and event-aware/resumable wait features.
func TestRemoteWaitModesRequireExplicitLocation(t *testing.T) {
	cs, f := located(t)
	for _, until := range []string{"exit", "status"} {
		for _, returnAfter := range []string{"", "1ms"} {
			args := map[string]any{"server": fakeHostOK, "until": until}
			if returnAfter != "" {
				args["return_after"] = returnAfter
			}
			for _, target := range []string{"", "block:r1"} {
				args["target"] = target
				f.reset()
				msg := callErr(t, cs, "rex_wait", args)
				want := "target is required when server is set"
				if target != "" {
					want = "session is required when server is set"
				}
				if !strings.Contains(msg, want) || !strings.Contains(msg, fakeHostOK) {
					t.Fatalf("%v: unexpected error %q", args, msg)
				}
				if calls := f.calls(); len(calls) != 0 {
					t.Fatalf("invalid remote wait invoked rex: %+v", calls)
				}
			}
		}
	}
}

func TestRemoteWaitWatchPreservesHostAndEnvironment(t *testing.T) {
	cs, f := located(t)
	for _, after := range []string{"", "1ns"} {
		f.reset()
		args := map[string]any{"server": fakeHostOK, "session": "session:r1", "target": "block:r1", "timeout": "none"}
		if after != "" {
			args["return_after"] = after
		}
		out := call(t, cs, "rex_wait", args)
		if out["server"] != fakeHostOK {
			t.Fatalf("remote wait result lost its host: %v", out)
		}
		if out["pending"] == true {
			// Resume without a server argument: the saved watch owns its host
			// and location, not the caller's default server or pane.
			out = call(t, cs, "rex_wait", map[string]any{"watch": out["watch"], "return_after": "5s"})
		}
		if out["server"] != fakeHostOK || out["ended"] != true || out["exit_code"] != float64(0) {
			t.Fatalf("remote watch result: %v", out)
		}
		c := f.one()
		if c.Server != fakeHostOK || c.joined() != "wait -s session:r1 block:r1 --json" {
			t.Fatalf("remote wait routing: %+v", c)
		}
		for _, key := range localEnv {
			if _, exists := c.Env[key]; exists {
				t.Fatalf("remote wait inherited %s: %+v", key, c)
			}
		}
	}
}

func TestRemoteStatusWaitUsesHostScopedClient(t *testing.T) {
	cli, f := newFake(t)
	s := New(Config{Rex: cli, Session: "session:x", Block: "block:me", CodeMode: CodeModeOff})
	defer s.Close()
	spec, err := s.waitSpec(waitIn{Server: fakeHostOK, Session: "session:r1", Target: "block:r1", Until: "status", Timeout: "1s"})
	if err != nil {
		t.Fatal(err)
	}
	out := s.runWait(context.Background(), spec, nil)
	if out.Server != fakeHostOK {
		t.Fatalf("status wait lost host: %+v", out)
	}
	calls := f.calls()
	if len(calls) == 0 || calls[0].joined() != "block inspect -s session:r1 block:r1 --json" {
		t.Fatalf("status target resolution: %+v", calls)
	}
	for _, c := range calls {
		if c.Server != fakeHostOK {
			t.Fatalf("status wait fell back to local execution: %+v", c)
		}
		for _, key := range localEnv {
			if _, exists := c.Env[key]; exists {
				t.Fatalf("status wait inherited %s: %+v", key, c)
			}
		}
	}
}

func TestWaitSpecUsesConfiguredRemoteDefaults(t *testing.T) {
	cli := &rexcli.Client{Server: fakeHostOK}
	s := New(Config{Rex: cli, Session: "session:r1", Block: "block:r1", CodeMode: CodeModeOff})
	defer s.Close()
	for _, until := range []string{"exit", "status"} {
		spec, err := s.waitSpec(waitIn{Until: until})
		if err != nil || spec.target != "block:r1" || spec.session != "session:r1" {
			t.Fatalf("configured defaults for %s: %+v, %v", until, spec, err)
		}
	}
}
