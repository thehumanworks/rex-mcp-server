package main

import "testing"

func TestResolveLocation(t *testing.T) {
	cases := []struct {
		name                           string
		server, flagSession, flagBlock string
		envSession, envBlock           string
		wantSession, wantBlock         string
		wantIgnored                    bool
	}{
		{name: "local inherits both", envSession: "session:x", envBlock: "block:me", wantSession: "session:x", wantBlock: "block:me"},
		{name: "local flags win", flagSession: "session:f", flagBlock: "block:f", envSession: "session:x", envBlock: "block:me", wantSession: "session:f", wantBlock: "block:f"},
		{name: "local mixes flag and env", flagSession: "session:f", envSession: "session:x", envBlock: "block:me", wantSession: "session:f", wantBlock: "block:me"},
		{name: "remote inherits nothing", server: "studio", envSession: "session:x", envBlock: "block:me", wantIgnored: true},
		{name: "remote with only -session keeps no env block", server: "studio", flagSession: "session:r", envSession: "session:x", envBlock: "block:me", wantSession: "session:r", wantIgnored: true},
		{name: "remote with only -block keeps no env session", server: "studio", flagBlock: "block:r", envSession: "session:x", envBlock: "block:me", wantBlock: "block:r", wantIgnored: true},
		{name: "remote with both flags", server: "studio", flagSession: "session:r", flagBlock: "block:r", envSession: "session:x", wantSession: "session:r", wantBlock: "block:r", wantIgnored: true},
		{name: "remote without env", server: "studio"},
	}
	for _, tc := range cases {
		got := resolveLocation(tc.server, tc.flagSession, tc.flagBlock, tc.envSession, tc.envBlock)
		if got.session != tc.wantSession || got.block != tc.wantBlock || got.ignoredEnv != tc.wantIgnored {
			t.Errorf("%s: got %+v, want session=%q block=%q ignored=%v", tc.name, got, tc.wantSession, tc.wantBlock, tc.wantIgnored)
		}
	}
}
