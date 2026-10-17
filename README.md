# rex-mcp-server

An [MCP](https://modelcontextprotocol.io) server that lets agents drive
[Rex](https://www.superlogical.com/rex), the terminal multiplexer. It is the
`/rex` skill turned into a toolkit: twelve tools cover sessions, tabs, panes,
terminals, connected apps, events, and Lua, and an escape hatch reaches every
method the Rex server API exposes.

The server shells out to the installed `rex` CLI, so it works wherever `rex`
works, including against remote hosts, and it inherits the CLI's permissions.
The CLI wrapper lives in one package (`internal/rexcli`) so a native client
library can replace it later without touching the tools.

## Install

```sh
go install github.com/thehumanworks/rex-mcp-server/cmd/rex-mcp@latest
# or, from a checkout:
make install
```

Requires Go 1.27+ and a `rex` binary on `PATH` (or pass `-rex /path/to/rex`).

## Configure a client

Claude Code:

```sh
claude mcp add rex -- rex-mcp
```

Codex (`~/.codex/config.toml`):

```toml
[mcp_servers.rex]
command = "rex-mcp"
```

Claude Desktop, Cursor, and others take the same shape: command `rex-mcp`, no
arguments, stdio transport. For a shared or remote setup run
`rex-mcp -http 127.0.0.1:8765` and point the client at that URL (streamable
HTTP). Bind to localhost only; the server has no authentication of its own.

When the client runs inside a Rex pane, `REX_SESSION` and `REX_BLOCK` are
inherited and become the default targets, and the server refuses to type into
the agent's own pane. Outside Rex, tools need an explicit `session`.

Flags: `-rex`, `-server` (Rex host label, like `rex --server`), `-rex-timeout`,
`-session`, `-block`, `-http`, `-codemode`, `-log-level`, `-version`.
Environment: `REX_MCP_REX`, `REX_MCP_SERVER`, `REX_MCP_CODEMODE`, `REX_MCP_LOG`.

## Tools

| Tool | Does |
| --- | --- |
| `rex_whoami` | Server, identity, and the caller's own session and pane. |
| `rex_inspect` | Sessions, one session's tabs and panes (with processes), a window, a block and its methods, clients, block types, server status, hosts. |
| `rex_run` | Start a program or shell in a new tab or split; optionally wait for it and return exit code and screen. |
| `rex_capture` | A pane's screen (text, HTML, or VT) plus its foreground process and last exit. |
| `rex_send` | Type text and key presses into a pane. |
| `rex_wait` | Block until a program exits, a pane, tab, or session closes, or (`until=status`) a program reports a status: an agent's turn ending, needing the user, failing. Long waits resume across calls as watches. |
| `rex_session` | List, create, rename, reorder, kill sessions. |
| `rex_layout` | Focus, zoom, move, swap, rename, close panes and tabs; reorder tabs. |
| `rex_client` | List connected Rex apps and perform app actions (show a session, switch tabs, font size, sidebar). |
| `rex_events` | Cursor-based reads from a background event stream, with filters and blocking waits of any length. |
| `rex_do` | Run init.lua actions, block actions, or Lua scripts. |
| `rex_api` | List, describe, and call any server or block method. |
| `rex_code` | Run a JavaScript program that calls the tools above, with in-script `search` and `describe` (code mode). |

Every tool takes optional `session`, `block`/`window` where relevant, and
`server` for another host. Read-only and destructive tools carry the matching
MCP annotations.

## Code mode

`rex_code` follows the code mode pattern of Cloudflare's `@cloudflare/codemode`
and pi's codemode extension: instead of one tool call per step, the agent
writes a script and the server runs it in a sandbox. Inside the script the
tools are async methods on a `rex` object, discovery is incremental, and only
the return value and console output come back:

```js
const found = await search("resize a pane");        // ranked paths: rex.*, api.*, block.*
const sig = await describe("api.session.resize_pane"); // TypeScript types + how to call
const s = await rex.inspect({what: "session"});
const screens = await Promise.all(
  s.summary.windows[0].blocks.map(b => rex.capture({block: b.block_id})));
return screens.map(x => x.screen.split("\n")[0]);
```

Code mode is provided by the
[codemode-go](https://github.com/thehumanworks/codemode-go) library; this
server only adds the Rex catalogue (`api.*` and `block.*` methods from
`rex api list`) and the per-call `server` override. The sandbox is QuickJS
compiled to WebAssembly, run by wazero (no cgo). It has no network, no
environment, an empty read-only filesystem and no timers; tool calls go
through the server's own handlers with the same validation, and run
concurrently up to a small limit. Each script has a wall-clock timeout
(default 60s, `timeout` argument, max 10m), a 64 MiB heap, a cap on tool
calls, and clipped output.
`describe("rex")` returns the whole namespace as TypeScript declarations;
`rex://code/types` serves the same text as a resource.

`-codemode on` (default) offers `rex_code` next to the other tools, `only`
exposes just `rex_code` so the tool list costs one schema, and `off` removes
it.

## Resources and prompts

Resources: `rex://skill` (the agent guide), `rex://api` and
`rex://api/{method}`, `rex://docs` and `rex://docs/{path}` (fetched from the
Rex documentation site), `rex://sessions`, `rex://session/{id}`, and
`rex://session/{id}/block/{block}/screen`. The last three support
`resources/subscribe`; the server keeps a Rex event stream running for each
subscribed session and sends `notifications/resources/updated` as things change.

Prompts (shown as `/mcp__rex__<name>` in Claude Code): `rex-guide`,
`dev-layout`, `run-and-report`, `watch-pane`, `triage-sessions`.

## Events

`rex_events` starts `rex events --json` per scope on first use and keeps the
last 2000 events in a ring buffer. Each call returns a cursor; passing it back
returns everything since, and `wait` blocks until an event matches the filter.
Gaps are reported when a buffer wraps. Idle streams stop after 15 minutes
unless a subscription or a blocked wait keeps them. The cursor model is
designed so the same buffer can back the MCP Events draft when clients adopt
it.

## Waiting and timeouts

Three layers limit how long a tool call can take, and only the first two
belong to this server:

1. **The condition's deadline.** `rex_wait timeout` and `rex_events wait`
   say how long the server keeps waiting for the condition. Both take a
   duration (`30s`, `10m`) or `none`, which waits until the condition is met,
   the client cancels, or the Rex server disconnects. There is no cap of the
   server's own.
2. **The script's limit.** Inside `rex_code`, the script's `timeout` (default
   60s, maximum 10m) bounds every tool call the script makes.
3. **The client's request deadline.** Every MCP client gives a tool call a
   hard wall-clock limit that no server can extend; it then abandons the
   call and sends `notifications/cancelled`, which this server honours by
   stopping the wait and the `rex` process behind it. In Claude Code (read
   from the 2.1.301 binary) the limit is 60000 ms by default and is set by
   the `timeout` field (milliseconds) of the server's entry in `.mcp.json`
   or `claude mcp add --json`, or else by the `MCP_TOOL_TIMEOUT` environment
   variable of the `claude` process; values under 1000 ms are ignored. It is
   passed to the MCP SDK as the maximum total time, so this server's
   progress notifications, which other clients use to reset their timers,
   do not extend it. A call that ends with a request timeout and no result
   from this server hit this layer; the server sees only the cancellation.

A wait that must outlast layer 3 is split into resumable calls. `rex_wait`
takes `return_after`: the server starts the wait as a **watch**, blocks for
at most `return_after`, and returns `{pending: true, watch: "w3", ...}` with
the last status seen. The watch keeps running on the server until its own
`timeout`. Later calls `rex_wait watch=w3 return_after=45s` resume it; the
one that finds it finished gets the full result, which stays readable for 10
minutes. A watch nobody resumes for 15 minutes is cancelled; `cancel=true`
cancels one now and `list=true` shows them all. `rex_events` is resumable by
construction: pass the cursor along and nothing between calls is lost.

### Waiting for a program's status

`rex_wait until=status` waits for the pane's program to report a state
through the [Program Status Protocol](https://www.superlogical.com/rex/docs/build/program-status)
(OSC 7501), which Claude Code and other agents emit. The states are `idle`
(at rest, waiting for the next instruction), `working`, `done` (finished and
not yet seen), `blocked` (needs the user: `kind` is `permission`,
`question`, or `auth`), and `error`. By default the wait ends on any state
but `working`; `states` narrows it. Message updates that keep the state
`working` never end a wait. The process exiting (`outcome: exited`, with
`exit_code`), the record being removed (`removed`), and the pane closing
(`closed`) end the wait too, because no further status can come.

The server subscribes to the session's events before it reads the current
records, so a transition between the read and the first poll is still in
the buffer; a state that already matches returns at once with
`already: true`. To wait for the *next* completion after sending a prompt,
take a `rex_events` cursor first and pass it as `cursor`: only changes after
it count and the current state is not consulted, so the `idle` left over
from the previous turn cannot end the wait early. `record` selects a status
record id (default the root record, `*` for any).

```text
rex_events  session=S                                  → cursor 41
rex_send    block=B text="fix the tests" enter=true
rex_wait    target=B until=status cursor=41 timeout=20m return_after=45s
            → {pending: true, watch: "w1", last_status: {state: "working", msg: "running go test"}}
rex_wait    watch=w1 return_after=45s
            → {ended: true, outcome: "status", state: "blocked", record: {kind: "permission", msg: "Allow Bash?"}}
```

Short forms: `rex_wait target=B until=status timeout=30s` (one call, under
the client deadline) and `rex_wait target=B` (process exit, unchanged from
earlier versions: `ended`, `exit_code`, `timed_out`, `payload`). The same
tools are available in `rex_code` as `rex.wait` and `rex.events`;
`describe("rex.wait")` shows the arguments.

Limits worth knowing: 32 watches per server; the event buffer holds 2000
events per session, and a wait that finds a gap re-reads the current state
instead of trusting the stream; a `rex events` stream that dies is
restarted and the state re-read, and a wait gives up after three failures
in a row. `until=status` needs a terminal pane and full event delivery from
the Rex server; it says nothing about programs that do not report status.

## Development

`mise.toml` declares the toolchain: `mise install` fetches the Go version
that go.mod asks for, then

```sh
mise run build    # bin/rex-mcp (make build)
mise run test     # unit tests; the integration test runs when a Rex server answers
mise run lint     # gofmt and go vet
mise run run-http # serve on 127.0.0.1:8765 with info logging
```

The `make` targets behind them work with any matching Go. `flake.nix`
offers the same through Nix (`nix develop`, `nix build`, `nix run`); it was
written without a Nix installation to test it on, so expect to fill in the
`vendorHash` it asks for on the first build.

The integration test (`internal/server/integration_test.go`) creates a scratch
session named `mcp-test-*`, exercises every tool, resource, and prompt against
it, and kills it afterwards. It skips when `rex whoami` fails.
