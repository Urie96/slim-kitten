package main

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// startFakeKitty starts a unix socket listener that hands the accepted
// connection to handler, emulating the kitty side of the protocol.
func startFakeKitty(t *testing.T, handler func(conn net.Conn, rd *bufio.Reader) error) string {
	t.Helper()
	// Keep the socket path short: macOS sockaddr_un.sun_path is limited to
	// 104 bytes including the NUL terminator, and t.TempDir() embeds the full
	// test name, which overflows under Nix build directories.
	dir, err := os.MkdirTemp("", "sk")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		if err := handler(conn, bufio.NewReader(conn)); err != nil {
			t.Errorf("fake kitty: %v", err)
		}
	}()
	return "unix:" + socket
}

// readCommandFrame reads one DCS framed command from the connection.
func readCommandFrame(rd *bufio.Reader) (map[string]any, error) {
	prefix := []byte(dcsPrefix)
	window := make([]byte, 0, len(prefix))
	for !bytes.Equal(window, prefix) {
		b, err := rd.ReadByte()
		if err != nil {
			return nil, err
		}
		window = append(window, b)
		if len(window) > len(prefix) {
			window = window[1:]
		}
	}
	var body []byte
	for {
		b, err := rd.ReadByte()
		if err != nil {
			return nil, err
		}
		if b == 0x1b {
			next, err := rd.ReadByte()
			if err != nil {
				return nil, err
			}
			if next == '\\' {
				break
			}
			body = append(body, b, next)
			continue
		}
		body = append(body, b)
	}
	var frame map[string]any
	if err := json.Unmarshal(body, &frame); err != nil {
		return nil, fmt.Errorf("invalid JSON %q: %w", body, err)
	}
	return frame, nil
}

func sendResponse(conn net.Conn, body string) error {
	_, err := conn.Write([]byte(dcsPrefix + body + dcsSuffix))
	return err
}

func payloadOf(t *testing.T, frame map[string]any) map[string]any {
	t.Helper()
	payload, ok := frame["payload"].(map[string]any)
	if !ok {
		t.Fatalf("frame has no payload: %v", frame)
	}
	return payload
}

func TestRunStreamsStdinAndReturnsExitCode(t *testing.T) {
	t.Setenv("KITTY_WINDOW_ID", "")
	addr := startFakeKitty(t, func(conn net.Conn, rd *bufio.Reader) error {
		var streamed []byte
		streamID := ""
		asyncID := ""
		first := true
		for {
			frame, err := readCommandFrame(rd)
			if err != nil {
				return err
			}
			if got := frame["cmd"]; got != "run" {
				return fmt.Errorf("cmd = %v", got)
			}
			if first {
				first = false
				streamID, _ = frame["stream_id"].(string)
				asyncID, _ = frame["async"].(string)
				if streamID == "" || asyncID == "" {
					return fmt.Errorf("missing stream_id/async: %v", frame)
				}
				if frame["stream"] != true {
					return fmt.Errorf("first frame not marked as a stream: %v", frame)
				}
				if _, has := frame["no_response"]; has {
					return fmt.Errorf("socket frames must not set no_response: %v", frame)
				}
				if err := sendResponse(conn, `{"ok":true,"stream":true}`); err != nil {
					return err
				}
			} else if frame["stream"] == true {
				return fmt.Errorf("only the first frame may set stream: %v", frame)
			}
			payload := payloadOf(t, frame)
			if got, _ := payload["stream_id"].(string); got != streamID {
				return fmt.Errorf("payload stream_id = %q, want %q", got, streamID)
			}
			data, err := base64.StdEncoding.DecodeString(payload["data"].(string))
			if err != nil {
				return err
			}
			if len(data) == 0 {
				break // end of stream
			}
			streamed = append(streamed, data...)
		}
		if string(streamed) != "hello stdin" {
			return fmt.Errorf("streamed stdin = %q", streamed)
		}
		return sendResponse(conn, `{"ok":true,"data":{"stdout":"`+
			base64.StdEncoding.EncodeToString([]byte("hi out"))+`","stderr":"`+
			base64.StdEncoding.EncodeToString([]byte("hi err"))+
			`","exit_code":7,"exit_status":1792}}`)
	})

	var stdout, stderr bytes.Buffer
	code := realMain([]string{"--to", addr, "@", "run", "cat"},
		strings.NewReader("hello stdin"), &stdout, &stderr)
	if code != 7 {
		t.Fatalf("exit code = %d, want 7 (stderr: %s)", code, stderr.String())
	}
	if stdout.String() != "hi out" {
		t.Errorf("stdout = %q", stdout.String())
	}
	if stderr.String() != "hi err" {
		t.Errorf("stderr = %q", stderr.String())
	}
}

func TestRunWithNoStdinStillSendsEmptyChunk(t *testing.T) {
	t.Setenv("KITTY_WINDOW_ID", "")
	frames := 0
	addr := startFakeKitty(t, func(conn net.Conn, rd *bufio.Reader) error {
		for {
			frame, err := readCommandFrame(rd)
			if err != nil {
				return err
			}
			frames++
			if frame["stream"] == true {
				if err := sendResponse(conn, `{"ok":true,"stream":true}`); err != nil {
					return err
				}
			}
			payload := payloadOf(t, frame)
			if payload["data"] == "" {
				return sendResponse(conn, `{"ok":true,"data":{"stdout":"","stderr":"","exit_code":0,"exit_status":0}}`)
			}
		}
	})

	var stdout, stderr bytes.Buffer
	code := realMain([]string{"--to", addr, "@", "run", "true"},
		strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code = %d (stderr: %s)", code, stderr.String())
	}
	if frames != 1 {
		t.Errorf("got %d frames, want 1", frames)
	}
}

func TestLsPrintsJSON(t *testing.T) {
	t.Setenv("KITTY_WINDOW_ID", "")
	addr := startFakeKitty(t, func(conn net.Conn, rd *bufio.Reader) error {
		frame, err := readCommandFrame(rd)
		if err != nil {
			return err
		}
		if frame["cmd"] != "ls" || frame["payload"].(map[string]any)["data"] != "/tmp" {
			return fmt.Errorf("unexpected command: %v", frame)
		}
		if _, has := frame["async"]; has {
			return fmt.Errorf("ls must not be asynchronous: %v", frame)
		}
		return sendResponse(conn, `{"ok":true,"data":[{"id":1,"title":"hi"}]}`)
	})

	var stdout, stderr bytes.Buffer
	code := realMain([]string{"--to", addr, "@", "ls", "/tmp"},
		strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code = %d (stderr: %s)", code, stderr.String())
	}
	if got, want := stdout.String(), `[{"id":1,"title":"hi"}]`+"\n"; got != want {
		t.Errorf("stdout = %q, want %q", got, want)
	}
}

func TestStringResponseIsPrintedVerbatim(t *testing.T) {
	t.Setenv("KITTY_WINDOW_ID", "")
	addr := startFakeKitty(t, func(conn net.Conn, rd *bufio.Reader) error {
		if _, err := readCommandFrame(rd); err != nil {
			return err
		}
		return sendResponse(conn, `{"ok":true,"data":"line one\nline two\n"}`)
	})

	var stdout, stderr bytes.Buffer
	code := realMain([]string{"--to", addr, "@", "get-text"},
		strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code = %d (stderr: %s)", code, stderr.String())
	}
	if got, want := stdout.String(), "line one\nline two\n"; got != want {
		t.Errorf("stdout = %q, want %q", got, want)
	}
}

func TestErrorResponse(t *testing.T) {
	t.Setenv("KITTY_WINDOW_ID", "")
	addr := startFakeKitty(t, func(conn net.Conn, rd *bufio.Reader) error {
		if _, err := readCommandFrame(rd); err != nil {
			return err
		}
		return sendResponse(conn, `{"ok":false,"error":"not allowed"}`)
	})

	var stdout, stderr bytes.Buffer
	code := realMain([]string{"--to", addr, "@", "ls"},
		strings.NewReader(""), &stdout, &stderr)
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "not allowed") {
		t.Errorf("stderr = %q", stderr.String())
	}
}

func TestSocketFailureFallsBackToTTY(t *testing.T) {
	t.Setenv("KITTY_WINDOW_ID", "")
	t.Setenv("TMUX", "")
	var written []byte
	var stdout, stderr bytes.Buffer
	c := &client{
		opts:   options{address: "unix:" + filepath.Join(t.TempDir(), "nope"), timeout: time.Second},
		in:     strings.NewReader(""),
		out:    &stdout,
		errOut: &stderr,
		ttyWrite: func(data []byte) error {
			written = append(written, data...)
			return nil
		},
	}
	if code, err := c.dispatch("send-text", []string{`hi\n`}); err != nil || code != 0 {
		t.Fatalf("dispatch = %d, %v (stderr: %s)", code, err, stderr.String())
	}
	out := string(written)
	if !strings.HasPrefix(out, dcsPrefix) {
		t.Fatalf("expected a DCS escape code, got %q", out)
	}
	if !strings.Contains(out, `"no_response":true`) {
		t.Errorf("tty frames must set no_response: %q", out)
	}
	var frame map[string]any
	if err := json.Unmarshal([]byte(out[len(dcsPrefix):len(out)-len(dcsSuffix)]), &frame); err != nil {
		t.Fatal(err)
	}
	payload := frame["payload"].(map[string]any)
	if payload["data"] != "base64:"+base64.StdEncoding.EncodeToString([]byte("hi\n")) {
		t.Errorf("send-text payload data = %v", payload["data"])
	}
}

func TestRunInTTYModeSendsChunksWithoutWaiting(t *testing.T) {
	t.Setenv("KITTY_WINDOW_ID", "")
	t.Setenv("TMUX", "")
	var frames []map[string]any
	var stdout, stderr bytes.Buffer
	c := &client{
		opts:   options{tty: true, timeout: time.Second},
		in:     strings.NewReader("abc"),
		out:    &stdout,
		errOut: &stderr,
		ttyWrite: func(data []byte) error {
			s := string(data)
			if !strings.HasPrefix(s, dcsPrefix) || !strings.HasSuffix(s, dcsSuffix) {
				return fmt.Errorf("not a DCS frame: %q", s)
			}
			var f map[string]any
			if err := json.Unmarshal([]byte(s[len(dcsPrefix):len(s)-len(dcsSuffix)]), &f); err != nil {
				return err
			}
			frames = append(frames, f)
			return nil
		},
	}
	if code, err := c.dispatch("run", []string{"cat"}); err != nil || code != 0 {
		t.Fatalf("dispatch = %d, %v (stderr: %s)", code, err, stderr.String())
	}
	if len(frames) != 2 {
		t.Fatalf("got %d frames, want 2: %v", len(frames), frames)
	}
	for _, f := range frames {
		if f["no_response"] != true {
			t.Errorf("frame is not fire-and-forget: %v", f)
		}
		if _, has := f["async"]; has {
			t.Errorf("tty frames should not carry an async id: %v", f)
		}
	}
	var got []byte
	for _, f := range frames {
		raw, err := base64.StdEncoding.DecodeString(payloadOf(t, f)["data"].(string))
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, raw...)
	}
	if string(got) != "abc" {
		t.Errorf("streamed data = %q", got)
	}
}

func TestGenericCommandIsForwarded(t *testing.T) {
	t.Setenv("KITTY_WINDOW_ID", "")
	addr := startFakeKitty(t, func(conn net.Conn, rd *bufio.Reader) error {
		frame, err := readCommandFrame(rd)
		if err != nil {
			return err
		}
		if frame["cmd"] != "set-spacing" {
			return fmt.Errorf("cmd = %v", frame["cmd"])
		}
		if got := payloadOf(t, frame)["data"]; got != "margin=10" {
			return fmt.Errorf("data = %v", got)
		}
		return sendResponse(conn, `{"ok":true}`)
	})

	var stdout, stderr bytes.Buffer
	code := realMain([]string{"--to", addr, "@", "set-spacing", "margin=10"},
		strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code = %d (stderr: %s)", code, stderr.String())
	}
}

func TestSendTextExpandsEscapes(t *testing.T) {
	t.Setenv("KITTY_WINDOW_ID", "")
	addr := startFakeKitty(t, func(conn net.Conn, rd *bufio.Reader) error {
		frame, err := readCommandFrame(rd)
		if err != nil {
			return err
		}
		payload := payloadOf(t, frame)
		data, ok := payload["data"].(string)
		if !ok || !strings.HasPrefix(data, "base64:") {
			return fmt.Errorf("bad data field: %v", payload["data"])
		}
		raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(data, "base64:"))
		if err != nil {
			return err
		}
		if string(raw) != "你好\x1b[1m\n" {
			return fmt.Errorf("decoded text = %q", raw)
		}
		return sendResponse(conn, `{"ok":true}`)
	})

	var stdout, stderr bytes.Buffer
	code := realMain([]string{"--to", addr, "@", "send-text", `你好\x1b[1m\n`},
		strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code = %d (stderr: %s)", code, stderr.String())
	}
}
