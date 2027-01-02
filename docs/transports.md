# Client transports

The client in [`client/`](../client) gives an agent in a container, VM or remote sandbox one tool,
`interactive_feedback`, and carries each request to a human over a transport the installer picks.
The agent's side needs no Python, display or listener. To fit another product, configure one of
these transports or write a small `command` adapter.

## Choose a transport

The first file found is used: `$HUMAN_COPILOT_CONFIG`, `~/.config/human-copilot/config.json`, then
`/etc/human-copilot/config.json`. With none, the client uses `calls` if
`~/.local/bin/desktop-call` exists. Unknown fields are errors.

| Transport | Use it for | Settings |
| --- | --- | --- |
| `calls` | Operator-reviewed [desktop calls](#the-desktop-call-command) | `target` (default `ubuntu`), `command` |
| `command` | Any other product, such as `ssh`, `podman exec`, a chat bot or a queue CLI | `argv` |
| `http` | A relay or service, directly or through a proxy | `url`, `proxy`, `token_file`, `headers`, `ca_file`, `allow_plaintext_token` |
| `socket` | A Unix socket mounted into the container, or TCP on a private link | `address`: `unix:PATH` or `tcp:HOST:PORT` |
| `spool` | A shared folder and no other channel | `dir` |

```json
{"transport": "calls", "calls": {"target": "ubuntu"}}
{"transport": "command", "command": {"argv": ["ssh", "host", "human-copilot-adapter"]}}
{"transport": "http", "label": "build agent", "http": {"url": "https://pilot.example/v1",
  "proxy": "socks5h://127.0.0.1:9050", "token_file": "/run/secrets/pilot"}}
{"transport": "socket", "socket": {"address": "unix:/run/pilot.sock"}}
{"transport": "spool", "spool": {"dir": "/shared/pilot"}}
```

`label` replaces the default sender name (MCP client and folder name). `human-copilot check`
tests the route without asking anyone.

## Messages

Every transport carries the same two JSON objects. A receiver must ignore a request it cannot read.

```json
{"human_copilot": 1, "id": "32 hex digits", "from": "codex · shop", "mode": "choice",
 "summary": "Which host should I use?", "options": [{"value": "a", "label": "Host A", "hint": "10 min down"}],
 "expires": "2027-01-02T12:00:00Z"}
{"human_copilot": 1, "id": "the same id", "status": "answered", "choice": "a", "text": "optional note"}
```

| Mode | Request | Answer |
| --- | --- | --- |
| `checklist` | `steps`: 1–20 strings | `steps`: one `done`, `failed` or `not-done` per step, or only `text` |
| `choice` | `options`: 2–12 with unique `value` | `choice`: an offered `value`, or only `text` |
| `text` | | `text` |
| `ack` | | No further field needed |

`status` is `answered` or `declined`. `files` may list paths the agent can read. The summary and
steps hold up to 6,000 bytes, and a message up to 1 MiB. The client checks each answer against its
request. A mismatch, decline, timeout or lost connection is never reported as approval.

## Delivery per transport

- **command** runs `argv` without a shell, writes the request to stdin and reads the answer from
  stdout. A nonzero exit is an error, shown with stderr. `SIGTERM` withdraws the request.
- **http** sends `POST URL`. Reply `200` with the answer, or `202` and hold `GET URL/ID` until there
  is one. Repeat `202` while waiting. `DELETE URL/ID` withdraws. Unknown IDs get `404`. A repeated
  POST with one ID is the same request. Redirects are refused. Without `proxy`, the usual
  `HTTPS_PROXY`, `HTTP_PROXY` and `NO_PROXY` variables apply.
- **socket** sends the request and reads the answer as one line each. Closing withdraws.
  TCP has no authentication or encryption.
- **spool** writes `requests/ID.json` and reads `answers/ID.json`, both by rename. Removing the
  request withdraws it. Both sides need the same user ID on the folder.
- **calls** sends the request as the call text and waits with `desktop-call wait`. If the call is
  delivered instead of answered, the first reply to it is the answer. It withdraws with
  `desktop-call withdraw`. The call limit of 8,192 bytes covers the whole JSON object.

## The desktop-call command

`calls` suits a host where an operator reviews each message that leaves a desktop. The client needs a
`desktop-call` program in the container with these verbs. That program is not part of this project.

| Command | Result |
| --- | --- |
| `targets` | Prints the reachable destination IDs, separated by spaces |
| `send TARGET -m -` | Reads the text from stdin and prints a call ID: a desktop name, `-` and 32 hex digits |
| `wait ID` | Blocks until the operator decides, then prints one JSON object |
| `withdraw ID` | Takes back a call without a decision |
| `watch --reply-to ID` | Streams replies to a delivered call, one JSON object per line |

The object has `status` (`answered`, `rejected`, `approved` or `received`), `operator` (the answer JSON
for `answered`, a note for `rejected`), `message` (a reply's text), `folder` and `files` (each with a
`path` under `folder`).

## The human's side

`human-copilot receive --listen ADDR` is a reference receiver for `unix:PATH`, `tcp:HOST:PORT`,
`http:HOST:PORT` and `spool:DIR`. It asks at its own terminal, or passes requests on with
`--via CONFIG`, which also joins two transports. HTTP needs `--token-file` and has no TLS, so put it
behind a TLS proxy or an SSH tunnel outside loopback.

The [GNOME overlay and MCP server](../README.md) for a local desktop are separate. They do not read
this protocol.

## Trust

Treat request text as untrusted: show it as plain text, mark control characters and never run it.
The sender's `from` is a claim, so show the identity your channel provides. An answer is information
for the agent and grants no permission by itself.
