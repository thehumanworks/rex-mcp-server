package rexcli

import (
	"context"
	"testing"
	"time"
)

func TestParseMessage(t *testing.T) {
	cases := map[string]string{
		"Error: block target default not found: session scope: session \"x\" not found\n": "block target default not found: session scope: session \"x\" not found",
		"Error: unknown flag: --json\n\nUsage:\n  rex capture [flags]\n":                  "unknown flag: --json",
		"something else\n": "something else",
		"":                 "",
	}
	for in, want := range cases {
		if got := ParseMessage(in); got != want {
			t.Errorf("ParseMessage(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestGlobalArgs(t *testing.T) {
	c := &Client{Server: "studio", Timeout: 5 * time.Second}
	cmd := c.Command(context.Background(), "ls", "--json")
	want := []string{"rex", "--color=never", "--server", "studio", "--timeout", "5s", "ls", "--json"}
	if len(cmd.Args) != len(want) {
		t.Fatalf("args = %v, want %v", cmd.Args, want)
	}
	for i := range want {
		if cmd.Args[i] != want[i] {
			t.Fatalf("args = %v, want %v", cmd.Args, want)
		}
	}
}

func TestWith(t *testing.T) {
	c := &Client{Server: "a"}
	if c.With("") != c || c.With("a") != c {
		t.Fatal("With should return the same client for an empty or equal label")
	}
	if d := c.With("b"); d == c || d.Server != "b" || c.Server != "a" {
		t.Fatal("With should copy the client")
	}
}

func TestRunMissingBinary(t *testing.T) {
	c := &Client{Bin: "/nonexistent/rex-binary"}
	_, err := c.Run(context.Background(), "version")
	if err == nil {
		t.Fatal("expected error")
	}
	if _, ok := err.(*Error); !ok {
		t.Fatalf("expected *Error, got %T", err)
	}
}
