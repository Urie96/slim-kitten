package main

import (
	"bytes"
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"
)

func TestFrameJSON(t *testing.T) {
	t.Setenv("KITTY_WINDOW_ID", "")
	f := &frame{
		cmd:      "run",
		async:    "abc",
		stream:   true,
		streamID: "sid",
		payload: map[string]any{
			"stream_id": "sid",
			"cmdline":   []string{"cat", "a b"},
			"data":      "",
		},
	}
	want := dcsPrefix +
		`{"cmd":"run","version":[0,26,0],"async":"abc","stream":true,"stream_id":"sid",` +
		`"payload":{"cmdline":["cat","a b"],"data":"","stream_id":"sid"}}` +
		dcsSuffix
	if got := string(f.build()); got != want {
		t.Fatalf("frame mismatch:\n got %q\nwant %q", got, want)
	}
}

func TestFrameJSONIsPureASCI(t *testing.T) {
	t.Setenv("KITTY_WINDOW_ID", "")
	f := &frame{cmd: "action", payload: map[string]any{
		"action": "send_text 你好😀\x1b",
		"match":  "all",
	}}
	got := string(f.build())
	want := dcsPrefix + `{"cmd":"action","version":[0,26,0],"payload":{"action":"send_text \u4f60\u597d\ud83d\ude00\u001b","match":"all"}}` + dcsSuffix
	if got != want {
		t.Fatalf("frame mismatch:\n got %q\nwant %q", got, want)
	}
	if !isASCII(got) {
		t.Fatalf("started frame contains non-ASCII bytes: %q", got)
	}
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] > 127 {
			return false
		}
	}
	return true
}

func TestTmuxWrap(t *testing.T) {
	in := []byte(dcsPrefix + `{"a":1}` + dcsSuffix)
	want := "\x1bPtmux;" + strings.ReplaceAll(string(in), "\x1b", "\x1b\x1b") + "\x1b\\"
	if got := string(tmuxWrap(in)); got != want {
		t.Fatalf("tmuxWrap mismatch:\n got %q\nwant %q", got, want)
	}
}

func TestParseSocketAddress(t *testing.T) {
	cases := []struct {
		spec, network, address string
		wantErr                bool
	}{
		{spec: "unix:/tmp/kitty-sock", network: "unix", address: "/tmp/kitty-sock"},
		{spec: "unix:@kitty", network: "unix", address: "\x00kitty"},
		{spec: "tcp:127.0.0.1:1234", network: "tcp", address: "127.0.0.1:1234"},
		{spec: "tcp6:[::1]:1234", network: "tcp6", address: "[::1]:1234"},
		{spec: "tcp6:::1:1234", network: "tcp6", address: "[::1]:1234"},
		{spec: "fd:3", network: "fd", address: "3"},
		{spec: "tcp:127.0.0.1", wantErr: true},
		{spec: "unix", wantErr: true},
		{spec: "bogus:1", wantErr: true},
	}
	for _, c := range cases {
		network, address, err := parseSocketAddress(c.spec)
		if c.wantErr {
			if err == nil {
				t.Errorf("parseSocketAddress(%q) unexpectedly succeeded", c.spec)
			}
			continue
		}
		if err != nil {
			t.Errorf("parseSocketAddress(%q): %v", c.spec, err)
			continue
		}
		if network != c.network || address != c.address {
			t.Errorf("parseSocketAddress(%q) = (%q, %q), want (%q, %q)",
				c.spec, network, address, c.network, c.address)
		}
	}
}

func TestResponseReader(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()

	go func() {
		_, _ = server.Write([]byte("junk" + dcsPrefix + `{"ok":true,"data":"one"}` + dcsSuffix +
			dcsPrefix + `{"ok":true,"stream":true}` + dcsSuffix))
	}()

	r := newResponseReader(client, 2*time.Second)
	first, err := r.next()
	if err != nil {
		t.Fatal(err)
	}
	var s string
	if err := json.Unmarshal(first.data, &s); err != nil || s != "one" {
		t.Fatalf("first response data = %s (%v)", first.data, err)
	}
	second, err := r.next()
	if err != nil {
		t.Fatal(err)
	}
	if !second.ok || !second.stream {
		t.Fatalf("second response = %+v", second)
	}
}

func TestResponseReaderSplitAcrossReads(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()

	frameBytes := []byte(dcsPrefix + `{"ok":true,"data":[1,2]}` + dcsSuffix)
	go func() {
		for _, b := range frameBytes {
			_, _ = server.Write([]byte{b})
		}
	}()

	r := newResponseReader(client, 2*time.Second)
	resp, err := r.next()
	if err != nil {
		t.Fatal(err)
	}
	if got := string(bytes.TrimSpace(resp.data)); got != "[1,2]" {
		t.Fatalf("data = %q", got)
	}
}
