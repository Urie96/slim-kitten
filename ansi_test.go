package main

import "testing"

// Cases taken from kitty_tests/datatypes.py:test_expand_ansi_c_escapes
func TestExpandANSICEscapes(t *testing.T) {
	cases := []struct{ src, want string }{
		{"abc", "abc"},
		{`a\ab`, "a\x07b"},
		{`a\eb`, "a\x1bb"},
		{"a\r\nb", "a\r\nb"},
		{`a\c b`, "a\x00b"},
		{`a\c`, `a\c`},
		{`a\x1bb`, "a\x1bb"},
		{`a\x1b`, "a\x1b"},
		{`a\x1`, "a\x01"},
		{`a\x1g`, "a\x01g"},
		{`a\z"`, `a\z"`},
		{`a\123b`, "aSb"},
		{`a\128b`, "a\n8b"},
		{`a\u1234e`, "a\u1234e"},
		{`a\U1f1eez`, "a\U0001f1eez"},
		{`a\x1\`, "a\x01\\"},
		{`a\`, `a\`},
		{`\e\e`, "\x1b\x1b"},
		{`\x`, ""},
		{`\033[1m`, "\x1b[1m"},
	}
	for _, c := range cases {
		if got := ExpandANSICEscapes(c.src); got != c.want {
			t.Errorf("ExpandANSICEscapes(%q) = %q, want %q", c.src, got, c.want)
		}
	}
}

func TestExpandANSICEscapesKeepsUnicode(t *testing.T) {
	// codecs.decode(..., "unicode_escape") in the Python version mangled
	// non-ASCII input; we must not.
	for _, s := range []string{"你好", "héllo — ok", "😀", "a你好\x1b[1m"} {
		if got := ExpandANSICEscapes(s); got != s {
			t.Errorf("ExpandANSICEscapes(%q) = %q, want unchanged", s, got)
		}
	}
}
