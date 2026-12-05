// slim-kitten: a small, dependency free client for kitty's remote control
// protocol. It speaks two transports:
//
//   - the unix/tcp socket given by KITTY_LISTEN_ON (or --to), which supports
//     responses and streamed stdin, and
//   - the controlling terminal via DCS escape codes (--tty, or as a fallback
//     when no socket is reachable), which is fire-and-forget.
//
// Usage:
//
//	slim-kitten @ run 'cat >/tmp/out'
//	echo hi | slim-kitten @ run 'cat'
//	slim-kitten @ ls /tmp
//	slim-kitten --tty @ send-text 'hello\n'

package main

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
)

const programName = "slim-kitten"

type options struct {
	tty        bool   // force the terminal transport
	address    string // protocol:address, defaults to $KITTY_LISTEN_ON
	timeout    time.Duration
	timeoutSet bool
}

func usage(w io.Writer) {
	fmt.Fprintf(w, `Usage: %[1]s [options] @ <command> [args...]

Options:
  --to ADDRESS     Control the kitty instance listening on ADDRESS
                   (unix:/path, unix:@abstract, tcp:host:port, tcp6:[::1]:port, fd:N).
                   Defaults to $KITTY_LISTEN_ON.
  --tty            Always write escape codes to the controlling terminal and
                   do not wait for a response.
  --timeout SECS   How long to wait for a response from kitty (0 = forever).
                   Defaults to 15, or 120 for "run".
  -h, --help       Show this help.

Commands:
  @ run CMD...            Run a command, forwarding stdin, printing its output
                          and exiting with its exit code
  @ ls [path]             List directory contents
  @ launch [opts] CMD...  Launch in a new window/tab
  @ send-text "text"      Send text to the active window (\n, \e, \x1b supported)
  @ get-text              Get the text of the active window
  @ detach-window         Detach the current window
  @ close-window          Close the current window
  @ kitten KITTEN [args]  Run a kitten
  @ action ACTION [args]  Perform an action

Any other kitty remote control command is forwarded as-is, for example:
  %[1]s @ set-spacing margin=10
  %[1]s @ set-font-size 14

Examples:
  %[1]s @ run 'cat >/tmp/out'
  seq 3 | %[1]s @ run 'wc -l'
  %[1]s @ --match=all send-text 'hello'
`, programName)
}

func main() {
	os.Exit(realMain(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func realMain(argv []string, stdin io.Reader, stdout, stderr io.Writer) int {
	opts := options{timeout: 15 * time.Second}

parse_globals:
	for len(argv) > 0 {
		arg := argv[0]
		switch {
		case arg == "--tty":
			opts.tty = true
			argv = argv[1:]
		case arg == "--to" && len(argv) > 1:
			opts.address = argv[1]
			argv = argv[2:]
		case strings.HasPrefix(arg, "--to="):
			opts.address = strings.TrimPrefix(arg, "--to=")
			argv = argv[1:]
		case arg == "--timeout" && len(argv) > 1:
			d, err := parseTimeout(argv[1])
			if err != nil {
				return fail(stderr, err)
			}
			opts.timeout, opts.timeoutSet = d, true
			argv = argv[2:]
		case strings.HasPrefix(arg, "--timeout="):
			d, err := parseTimeout(strings.TrimPrefix(arg, "--timeout="))
			if err != nil {
				return fail(stderr, err)
			}
			opts.timeout, opts.timeoutSet = d, true
			argv = argv[1:]
		case arg == "-h" || arg == "--help":
			usage(stdout)
			return 0
		default:
			break parse_globals
		}
	}

	if len(argv) == 0 {
		usage(stderr)
		return 2
	}
	if argv[0] == "@" {
		argv = argv[1:]
	}
	if len(argv) == 0 {
		usage(stderr)
		return 2
	}
	if opts.address == "" {
		opts.address = os.Getenv("KITTY_LISTEN_ON")
	}
	if opts.address != "" {
		if _, _, err := parseSocketAddress(opts.address); err != nil {
			return fail(stderr, err)
		}
	}

	c := &client{opts: opts, in: stdin, out: stdout, errOut: stderr}
	code, err := c.dispatch(argv[0], argv[1:])
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", programName, err)
		if code == 0 {
			code = 1
		}
	}
	return code
}

func parseTimeout(s string) (time.Duration, error) {
	secs, err := strconv.ParseFloat(s, 64)
	if err != nil || secs < 0 {
		return 0, fmt.Errorf("invalid timeout %q", s)
	}
	return time.Duration(secs * float64(time.Second)), nil
}

func fail(w io.Writer, err error) int {
	fmt.Fprintf(w, "%s: %v\n", programName, err)
	return 1
}

// ── Client ────────────────────────────────────────────────────────────

type client struct {
	opts   options
	in     io.Reader
	out    io.Writer
	errOut io.Writer
	// ttyWrite overrides the terminal transport, for tests.
	ttyWrite func([]byte) error
}

func (c *client) dispatch(cmd string, args []string) (int, error) {
	if cmd == "run" {
		return c.run(args)
	}
	// Every other command is forwarded as-is; kitty validates the name and
	// options. A handful of commands need their args reshaped first, see
	// buildFrame.
	f, err := buildFrame(cmd, args)
	if err != nil {
		return 1, err
	}
	resp, err := c.call(f)
	if err != nil {
		return 1, err
	}
	return 0, c.printPayload(resp)
}

// call sends a single command and returns kitty's response, or nil when the
// terminal transport was used (which is fire-and-forget).
func (c *client) call(f *frame) (*response, error) {
	if c.opts.tty || c.opts.address == "" {
		return nil, c.sendViaTTY(f)
	}
	conn, err := dial(c.opts.address, c.opts.timeout)
	if err != nil {
		fmt.Fprintf(c.errOut, "%s: socket connect failed: %v (falling back to the terminal)\n", programName, err)
		return nil, c.sendViaTTY(f)
	}
	defer conn.Close()
	if err := writeAll(conn, f.build()); err != nil {
		return nil, err
	}
	return newResponseReader(conn, c.opts.timeout).next()
}

func (c *client) sendViaTTY(f *frame) error {
	f.noResponse = true
	return c.writeTTY(f.build())
}

func (c *client) writeTTY(data []byte) error {
	if inTmux() {
		data = tmuxWrap(data)
	}
	if c.ttyWrite != nil {
		return c.ttyWrite(data)
	}
	tw := openTTY()
	defer tw.Close()
	return tw.write(data)
}

// ── The run command ───────────────────────────────────────────────────

type runResponse struct {
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr"`
	ExitCode   int    `json:"exit_code"`
	ExitStatus int    `json:"exit_status"`
}

func (c *client) run(args []string) (int, error) {
	if len(args) == 0 {
		return 1, errors.New("run: missing command to execute")
	}
	streamID := randomToken(32)
	asyncID := randomID(16)
	timeout := c.opts.timeout
	if !c.opts.timeoutSet {
		timeout = 120 * time.Second // a remote command may take a while
	}

	newFrame := func(data []byte, stream bool) *frame {
		return &frame{
			cmd:      "run",
			async:    asyncID,
			stream:   stream,
			streamID: streamID,
			payload: map[string]any{
				"stream_id": streamID,
				"cmdline":   args,
				"data":      base64.StdEncoding.EncodeToString(data),
			},
		}
	}

	if c.opts.tty || c.opts.address == "" {
		writeFrame := func(data []byte) error {
			f := newFrame(data, false)
			f.noResponse = true
			f.async = "" // fire-and-forget: no response is read from the tty
			return c.writeTTY(f.build())
		}
		if err := c.streamStdin(writeFrame); err != nil {
			return 1, err
		}
		return 0, nil
	}

	conn, err := dial(c.opts.address, timeout)
	if err != nil {
		fmt.Fprintf(c.errOut, "%s: socket connect failed: %v (falling back to the terminal)\n", programName, err)
		c.opts.tty = true
		return c.run(args)
	}
	defer conn.Close()

	reader := newResponseReader(conn, timeout)
	var final *response
	sendChunk := func(data []byte, stream bool) error {
		if err := writeAll(conn, newFrame(data, stream).build()); err != nil {
			return err
		}
		if !stream {
			return nil
		}
		// The first packet of a stream is acknowledged before we may continue.
		resp, err := reader.next()
		if err != nil {
			return err
		}
		if !(resp.ok && resp.stream) {
			final = resp // an error (or an eager final response) already
		}
		return nil
	}

	first := true
	chunk := make([]byte, 4096)
	for final == nil && !stdinIsTerminal(c.in) {
		n, readErr := c.in.Read(chunk)
		if n > 0 {
			if err := sendChunk(chunk[:n], first); err != nil {
				return 1, err
			}
			first = false
			continue
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return 1, readErr
		}
	}
	if final == nil {
		// The empty chunk marks the end of the streamed data.
		if err := sendChunk(nil, first); err != nil {
			return 1, err
		}
	}
	if final == nil {
		final, err = reader.next()
		if err != nil {
			return 1, err
		}
	}
	return c.handleRunResponse(final)
}

func (c *client) handleRunResponse(resp *response) (int, error) {
	if resp == nil {
		return 0, nil
	}
	if resp.errMsg != "" {
		if resp.tb != "" {
			fmt.Fprintln(c.errOut, resp.tb)
		}
		return 1, errors.New(resp.errMsg)
	}
	if len(resp.data) == 0 || string(resp.data) == "null" {
		return 0, nil
	}
	var rr runResponse
	if err := json.Unmarshal(resp.data, &rr); err != nil {
		return 1, fmt.Errorf("unexpected response to run: %s", truncate(resp.data, 300))
	}
	stdout, err := base64.StdEncoding.DecodeString(rr.Stdout)
	if err != nil {
		return 1, fmt.Errorf("invalid base64 in run response: %w", err)
	}
	stderr, err := base64.StdEncoding.DecodeString(rr.Stderr)
	if err != nil {
		return 1, fmt.Errorf("invalid base64 in run response: %w", err)
	}
	if len(stdout) > 0 {
		_, _ = c.out.Write(stdout)
	}
	if len(stderr) > 0 {
		_, _ = c.errOut.Write(stderr)
	}
	return rr.ExitCode, nil
}

// stdinIsTerminal reports whether r is an interactive terminal. kitty's run
// command does not read stdin when it is a terminal (nothing would ever
// terminate the input), it just sends the empty end-of-data chunk.
func stdinIsTerminal(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

// streamStdin forwards stdin in 4096 byte chunks followed by an empty chunk
// that signals EOF, matching kitty's run protocol.
func (c *client) streamStdin(write func([]byte) error) error {
	if stdinIsTerminal(c.in) {
		return write(nil)
	}
	chunk := make([]byte, 4096)
	for {
		n, err := c.in.Read(chunk)
		if n > 0 {
			if err := write(chunk[:n]); err != nil {
				return err
			}
		}
		if err == io.EOF {
			return write(nil)
		}
		if err != nil {
			return err
		}
	}
}

// ── Payload construction for the non-streaming commands ───────────────

func buildFrame(cmd string, args []string) (*frame, error) {
	f := &frame{cmd: cmd}
	switch cmd {
	case "kitten":
		if len(args) == 0 {
			return nil, errors.New("kitten: missing kitten name")
		}
		f.payload = map[string]any{"kitten": args[0], "args": args[1:]}
	case "action":
		// The action command takes the action name plus its arguments as a
		// single space joined string under the "action" key.
		payload, positional := parseOptions(args)
		if len(positional) > 0 {
			payload["action"] = strings.Join(positional, " ")
		}
		// kitty names the window matcher "match_window" for actions.
		if v, ok := payload["match"]; ok {
			delete(payload, "match")
			payload["match_window"] = v
		}
		f.payload = payload
	case "send_text", "send-text":
		payload, positional := parseOptions(args)
		if len(positional) > 0 {
			data := ExpandANSICEscapes(strings.Join(positional, " "))
			payload["data"] = "base64:" + base64.StdEncoding.EncodeToString([]byte(data))
		}
		f.payload = payload
	case "launch":
		payload, positional := parseOptions(args)
		// launch wants the command to run as a list of args, not as data.
		payload["args"] = positional
		f.payload = payload
	default:
		payload, positional := parseOptions(args)
		if len(positional) > 0 {
			payload["data"] = strings.Join(positional, " ")
		}
		f.payload = payload
	}
	return f, nil
}

// parseOptions parses leading --key=value, --key value and boolean --flag
// options. Everything after the first non-option argument is positional.
func parseOptions(args []string) (map[string]any, []string) {
	payload := make(map[string]any)
	i := 0
	for i < len(args) {
		arg := args[i]
		if arg == "--" {
			i++
			break
		}
		if !strings.HasPrefix(arg, "--") {
			break
		}
		raw := arg[2:]
		var key string
		var val any
		if j := strings.IndexByte(raw, '='); j >= 0 {
			key, val = raw[:j], raw[j+1:]
			i++
		} else if i+1 < len(args) && !strings.HasPrefix(args[i+1], "--") {
			key, val = raw, args[i+1]
			i += 2
		} else {
			key, val = raw, true
			i++
		}
		payload[strings.ReplaceAll(key, "-", "_")] = val
	}
	return payload, args[i:]
}

// ── Response output ───────────────────────────────────────────────────

func (c *client) printPayload(resp *response) error {
	if resp == nil {
		return nil
	}
	if resp.errMsg != "" {
		if resp.tb != "" {
			fmt.Fprintln(c.errOut, resp.tb)
		}
		return errors.New(resp.errMsg)
	}
	if !resp.ok {
		if len(resp.data) > 0 {
			fmt.Fprintln(c.out, string(resp.data))
		}
		return errors.New("kitty reported a failure without an error message")
	}
	if len(resp.data) == 0 || string(resp.data) == "null" {
		return nil
	}
	var s string
	if err := json.Unmarshal(resp.data, &s); err == nil {
		fmt.Fprint(c.out, s)
		return nil
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, resp.data); err == nil {
		fmt.Fprintln(c.out, compact.String())
		return nil
	}
	fmt.Fprintln(c.out, string(resp.data))
	return nil
}

// ── Helpers ───────────────────────────────────────────────────────────

func randomToken(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(buf)
}

func randomID(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		panic(err)
	}
	return hex.EncodeToString(buf)
}
