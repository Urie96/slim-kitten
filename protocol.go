// Wire protocol: DCS framing, ASCII-safe JSON encoding and socket handling.
// The on-the-wire format follows kitty's own Go client (tools/cmd/at).

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

const (
	dcsPrefix = "\x1bP@kitty-cmd"
	dcsSuffix = "\x1b\\"
)

// protocolVersion is the version of the remote control protocol we speak.
// kitty refuses commands from a client whose major.minor is newer than its own.
var protocolVersion = [3]int{0, 26, 0}

// ── JSON encoding ─────────────────────────────────────────────────────
//
// All JSON sent to kitty is escaped to pure ASCII: the payload travels inside
// an escape sequence, and kitty's own encoder (and the Python original, via
// json.dumps(ensure_ascii=True)) does the same.

type field struct {
	key string
	val any
}

// ordered is a JSON object with a fixed key order.
type ordered []field

func encodeJSON(v any) []byte {
	buf := make([]byte, 0, 256)
	return appendJSON(buf, v)
}

func appendJSON(buf []byte, v any) []byte {
	switch x := v.(type) {
	case nil:
		return append(buf, "null"...)
	case bool:
		if x {
			return append(buf, "true"...)
		}
		return append(buf, "false"...)
	case int:
		return strconv.AppendInt(buf, int64(x), 10)
	case int64:
		return strconv.AppendInt(buf, x, 10)
	case uint:
		return strconv.AppendUint(buf, uint64(x), 10)
	case [3]int:
		buf = append(buf, '[')
		for i, n := range x {
			if i > 0 {
				buf = append(buf, ',')
			}
			buf = strconv.AppendInt(buf, int64(n), 10)
		}
		return append(buf, ']')
	case string:
		return appendEscapedString(buf, x)
	case []string:
		buf = append(buf, '[')
		for i, s := range x {
			if i > 0 {
				buf = append(buf, ',')
			}
			buf = appendEscapedString(buf, s)
		}
		return append(buf, ']')
	case []any:
		buf = append(buf, '[')
		for i, e := range x {
			if i > 0 {
				buf = append(buf, ',')
			}
			buf = appendJSON(buf, e)
		}
		return append(buf, ']')
	case ordered:
		buf = append(buf, '{')
		for i, f := range x {
			if i > 0 {
				buf = append(buf, ',')
			}
			buf = appendEscapedString(buf, f.key)
			buf = append(buf, ':')
			buf = appendJSON(buf, f.val)
		}
		return append(buf, '}')
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		buf = append(buf, '{')
		for i, k := range keys {
			if i > 0 {
				buf = append(buf, ',')
			}
			buf = appendEscapedString(buf, k)
			buf = append(buf, ':')
			buf = appendJSON(buf, x[k])
		}
		return append(buf, '}')
	case json.RawMessage:
		return append(buf, x...)
	default:
		panic(fmt.Sprintf("cannot encode %T as JSON", v))
	}
}

func appendEscapedString(buf []byte, s string) []byte {
	const lowerhex = "0123456789abcdef"
	buf = append(buf, '"')
	for _, r := range utf16.Encode([]rune(s)) {
		if ' ' <= r && r <= 126 && r != '\\' && r != '"' {
			buf = append(buf, byte(r))
			continue
		}
		switch r {
		case '"':
			buf = append(buf, '\\', '"')
		case '\\':
			buf = append(buf, '\\', '\\')
		case '\n':
			buf = append(buf, '\\', 'n')
		case '\t':
			buf = append(buf, '\\', 't')
		case '\r':
			buf = append(buf, '\\', 'r')
		case '\f':
			buf = append(buf, '\\', 'f')
		case '\b':
			buf = append(buf, '\\', 'b')
		default:
			buf = append(buf, '\\', 'u')
			for shift := 12; shift >= 0; shift -= 4 {
				buf = append(buf, lowerhex[r>>uint(shift)&0xF])
			}
		}
	}
	return append(buf, '"')
}

// ── Command framing ───────────────────────────────────────────────────

type frame struct {
	cmd        string
	noResponse bool
	async      string
	stream     bool
	streamID   string
	payload    map[string]any
}

func (f *frame) build() []byte {
	fields := ordered{
		{"cmd", f.cmd},
		{"version", protocolVersion},
	}
	if f.noResponse {
		fields = append(fields, field{"no_response", true})
	}
	if f.async != "" {
		fields = append(fields, field{"async", f.async})
	}
	if f.stream {
		fields = append(fields, field{"stream", true})
	}
	if f.streamID != "" {
		fields = append(fields, field{"stream_id", f.streamID})
	}
	if wid := kittyWindowID(); wid > 0 {
		fields = append(fields, field{"kitty_window_id", wid})
	}
	if f.payload != nil {
		fields = append(fields, field{"payload", f.payload})
	}
	out := make([]byte, 0, 256)
	out = append(out, dcsPrefix...)
	out = appendJSON(out, fields)
	out = append(out, dcsSuffix...)
	return out
}

func kittyWindowID() uint {
	n, err := strconv.ParseUint(os.Getenv("KITTY_WINDOW_ID"), 10, 32)
	if err != nil {
		return 0
	}
	return uint(n)
}

// ── Socket address parsing (mirrors kitty's parse_address_spec) ────────

func parseSocketAddress(spec string) (network, address string, err error) {
	proto, rest, found := strings.Cut(spec, ":")
	if !found {
		return "", "", fmt.Errorf("invalid socket address %q: expected protocol:address such as unix:/path", spec)
	}
	switch proto {
	case "unix":
		if strings.HasPrefix(rest, "@") {
			// Abstract UNIX socket: leading NUL byte.
			return "unix", "\x00" + rest[1:], nil
		}
		return "unix", rest, nil
	case "tcp", "tcp4", "tcp6", "ip", "ip4", "ip6":
		address, err := normalizeHostPort(rest)
		if err != nil {
			return "", "", fmt.Errorf("invalid %s address %q: %w", proto, rest, err)
		}
		return proto, address, nil
	case "fd":
		n, convErr := strconv.Atoi(rest)
		if convErr != nil || n < 0 {
			return "", "", fmt.Errorf("invalid file descriptor number %q", rest)
		}
		return "fd", rest, nil
	}
	return "", "", fmt.Errorf("unknown protocol %q in socket address %q", proto, spec)
}

// normalizeHostPort accepts both bracketed ("[::1]:1234") and bare
// ("::1:1234", as kitty's own address parser allows) IPv6 hosts.
func normalizeHostPort(s string) (string, error) {
	if _, _, err := net.SplitHostPort(s); err == nil {
		return s, nil
	}
	idx := strings.LastIndexByte(s, ':')
	if idx < 0 {
		return "", errors.New("missing port")
	}
	host, port := s[:idx], s[idx+1:]
	if _, err := strconv.Atoi(port); err != nil {
		return "", fmt.Errorf("invalid port %q", port)
	}
	if strings.ContainsRune(host, ':') {
		return net.JoinHostPort(host, port), nil
	}
	return s, nil
}

func dial(spec string, timeout time.Duration) (net.Conn, error) {
	network, address, err := parseSocketAddress(spec)
	if err != nil {
		return nil, err
	}
	if network == "fd" {
		fd, _ := strconv.Atoi(address)
		file := os.NewFile(uintptr(fd), "fd:"+address)
		if file == nil {
			return nil, fmt.Errorf("invalid file descriptor %d", fd)
		}
		defer file.Close()
		return net.FileConn(file)
	}
	return net.DialTimeout(network, address, timeout)
}

// ── Responses ─────────────────────────────────────────────────────────

type response struct {
	ok     bool
	stream bool
	data   json.RawMessage
	errMsg string
	tb     string
}

type rawResponse struct {
	Ok        *bool           `json:"ok"`
	Stream    bool            `json:"stream"`
	Data      json.RawMessage `json:"data"`
	Error     string          `json:"error"`
	Traceback string          `json:"tb"`
}

func parseResponse(serialized []byte) (*response, error) {
	var raw rawResponse
	if err := json.Unmarshal(serialized, &raw); err != nil {
		return nil, fmt.Errorf("invalid response from kitty: %w", err)
	}
	return &response{
		ok:     raw.Ok != nil && *raw.Ok,
		stream: raw.Stream,
		data:   raw.Data,
		errMsg: raw.Error,
		tb:     raw.Traceback,
	}, nil
}

// responseReader reads @kitty-cmd DCS frames from a socket.
type responseReader struct {
	conn    net.Conn
	buf     []byte
	timeout time.Duration
}

func newResponseReader(conn net.Conn, timeout time.Duration) *responseReader {
	return &responseReader{conn: conn, timeout: timeout}
}

func (r *responseReader) next() (*response, error) {
	prefix, suffix := []byte(dcsPrefix), []byte(dcsSuffix)
	for {
		if start := bytes.Index(r.buf, prefix); start >= 0 {
			if end := bytes.Index(r.buf[start+len(prefix):], suffix); end >= 0 {
				body := r.buf[start+len(prefix) : start+len(prefix)+end]
				r.buf = r.buf[start+len(prefix)+end+len(suffix):]
				return parseResponse(body)
			}
		}
		if r.timeout > 0 {
			if err := r.conn.SetReadDeadline(time.Now().Add(r.timeout)); err != nil {
				return nil, err
			}
		}
		chunk := make([]byte, 4096)
		n, err := r.conn.Read(chunk)
		if n > 0 {
			r.buf = append(r.buf, chunk[:n]...)
			continue
		}
		if err == nil {
			continue
		}
		if errors.Is(err, io.EOF) {
			if len(bytes.TrimSpace(r.buf)) == 0 {
				return nil, fmt.Errorf("kitty closed the connection without sending a response")
			}
			return nil, fmt.Errorf("incomplete response from kitty: %q", truncate(r.buf, 200))
		}
		return nil, err
	}
}

func truncate(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	s := string(b[:n])
	for !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s + "…"
}

// writeAll writes data to w, retrying short writes.
func writeAll(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}
