# slim-kitten

A small, dependency-free client for [kitty](https://sw.kovidgoyal.net/kitty/)'s
remote control protocol, written in Go. It is a drop-in replacement for the
Python `slim-kitten` script in `nur-packages`, with the same CLI:

```
slim-kitten [--tty] [--to ADDRESS] [--timeout SECS] @ <command> [args...]
```

## Why Go

| | Python version | this |
|---|---|---|
| `--help` latency (median) | 24.9 ms | ~1.4 ms |
| runtime dependency | python3 | none (static binary) |
| binary size | 13 KB script | ~2–3 MB stripped |
| third-party modules | 0 | 0 |

Everything it needs is in the standard library: `net` (unix/tcp sockets),
`encoding/json`, `encoding/base64`, `crypto/rand`.

## Build & install

```sh
go build -trimpath -ldflags='-s -w' -o slim-kitten .
install -m755 slim-kitten ~/.local/bin/
```

Nix users:

```sh
nix-build --no-out-link -E 'with import <nixpkgs> {}; callPackage ./default.nix {}'
```

`default.nix` uses `buildGoModule` with `vendorHash = null` (no dependencies) and
`CGO_ENABLED=0`, so the result is a statically linked binary with no runtime
closure.

## Usage

```sh
slim-kitten @ ls /tmp
slim-kitten @ run 'uname -a'
seq 5 | slim-kitten @ run 'wc -l'          # stdin is forwarded
slim-kitten @ send-text 'hello\nworld'     # \n \t \e \x1b \033 ... are expanded
slim-kitten @ action --match=id:1 new_tab
slim-kitten @ launch --type=tab nvim .
slim-kitten @ kitten hints --program=foo
```

`@ run` prints the remote command's stdout/stderr and exits with its exit code.
Other commands print the `data` field of the response (a string verbatim, JSON
otherwise).

Transport selection:

- `$KITTY_LISTEN_ON` (or `--to`) is used when set; it accepts `unix:/path`,
  `unix:@abstract`, `tcp:host:port`, `tcp6:[::1]:port` and `fd:N`.
- otherwise, or with `--tty`, escape codes are written to `/dev/tty` and kitty's
  reply is not awaited. Inside tmux the sequence is wrapped in tmux's DCS
  passthrough (`TMUX` environment variable).
- if the socket cannot be reached, the client warns on stderr and falls back to
  the terminal. A *malformed* address is a hard error instead of a fallback.
- exit codes: the command's own exit code for `run`, `1` for errors, `2` for
  usage errors.

## Protocol notes

Commands are sent as kitty DCS escape codes:

```
ESC P @kitty-cmd {json} ESC \
```

The JSON carries `cmd`, `version` (`[0,26,0]` — kitty refuses clients newer than
itself), optional `no_response`, `async`, `stream`, `stream_id`,
`kitty_window_id`, and a `payload` object.

`run` is a streamed, asynchronous command: the first packet sets `stream: true`
and kitty answers `{"ok":true,"stream":true}`; stdin is forwarded as base64
chunks of at most 4096 bytes, an empty chunk marks EOF, and the final response
carries base64 `stdout`/`stderr` plus `exit_code`. The `async` id is what lets
kitty route that final response back to this connection, which is why it is set
even though the Python version omitted it.

All JSON is escaped to pure ASCII (`\uXXXX`, surrogate pairs for astral
characters), because it travels inside an escape sequence.

## Differences from the Python version

- `expand_ansi_c_escapes` is a port of kitty's own implementation
  (`kitty/data-types.c`), not Python's `codecs.decode(..., "unicode_escape")`:
  `\e` and `\cX` work, octal escapes are capped at three digits, unknown escapes
  are preserved, and `\x1` at end of input behaves like kitty.
- **Non-ASCII arguments are no longer corrupted.** The Python version decoded to
  latin-1 and then encoded the result as UTF-8, so `@ send-text 你好` sent
  mojibake. (There is a regression test for this.)
- `@ run` now works with current kitty: it handles the stream handshake, sends
  the `async` id, decodes the response payload, prints stdout/stderr and exits
  with the remote exit code instead of dumping JSON.
- `--to=ADDR` and `--timeout SECS` are supported; `--help` documents everything.
- `--` terminates option parsing, and commands it does not know are forwarded to
  kitty verbatim (`@ set-spacing margin=10`, `@ set-font-size 14`, ...).

## Not implemented

- Password protected remote control (`--password`, `KITTY_PUBLIC_KEY`,
  X25519 + AES-256-GCM encryption of the command). Like the Python version, this
  client assumes kitty is configured with `allow_remote_control yes` (or a
  password is not required). Adding it would need `crypto/ecdh`, HKDF-SHA256 and
  AES-GCM — all in the standard library.
- Interactive `kitten @` shell, completion, and per-command option validation:
  options are passed through to kitty verbatim.

## Tests

```sh
go test ./...
```

The suite covers the ANSI escape table from kitty's own tests, DCS framing and
ASCII escaping, socket address parsing, and end-to-end runs against a fake kitty
server (stream handshake, stdin forwarding, exit codes, error responses, TTY
fallback). Command payloads for `send-text`, `action`, `launch`, `kitten`, `ls`
and `run` were diffed against the Python implementation and are identical apart
from the added `async`/`stream`/`stream_id` fields.
