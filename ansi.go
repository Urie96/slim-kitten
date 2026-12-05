// ANSI C escape sequence expansion, behaviourally compatible with kitty's
// defines.expand_ansi_c_escapes() (see kitty/data-types.c).
//
// Differences from Python's codecs "unicode_escape": \e and \c are supported,
// octal escapes are limited to three digits, and unknown escapes are preserved
// verbatim instead of raising. Input is processed as code points, so non-ASCII
// text passes through unchanged.

package main

const (
	stateNormal = iota
	statePrevEsc
	stateHexDigit
	stateOctDigit
	stateControlChar
)

func isHexDigit(ch rune) bool {
	return '0' <= ch && ch <= '9' || 'a' <= ch && ch <= 'f' || 'A' <= ch && ch <= 'F'
}

func hexValue(ch rune) int {
	switch {
	case '0' <= ch && ch <= '9':
		return int(ch - '0')
	case 'a' <= ch && ch <= 'f':
		return int(ch-'a') + 10
	default:
		return int(ch-'A') + 10
	}
}

// ExpandANSICEscapes expands C-style backslash escapes such as \n, \e, \x1b,
// \u00e9 and \033.
func ExpandANSICEscapes(src string) string {
	in := []rune(src)
	out := make([]rune, 0, len(in))
	state := stateNormal
	maxDigits := 0
	digits := make([]rune, 0, 8)

	writeDigits := func(base int) {
		if len(digits) > 0 {
			n := 0
			for _, d := range digits {
				n = n*base + hexValue(d)
			}
			out = append(out, rune(n))
			digits = digits[:0]
		}
		state = stateNormal
	}

	for idx := 0; idx < len(in); {
		ch := in[idx]
		idx++
		switch state {
		case stateNormal:
			if ch == '\\' && idx < len(in) {
				state = statePrevEsc
				continue
			}
			out = append(out, ch)

		case stateControlChar:
			out = append(out, ch&0x1f)
			state = stateNormal

		case stateHexDigit:
			if len(digits) < maxDigits && isHexDigit(ch) {
				digits = append(digits, ch)
				if idx >= len(in) {
					writeDigits(16)
				}
			} else {
				writeDigits(16)
				idx--
			}

		case stateOctDigit:
			if '0' <= ch && ch <= '7' && len(digits) < maxDigits {
				digits = append(digits, ch)
				if idx >= len(in) {
					writeDigits(8)
				}
			} else {
				writeDigits(8)
				idx--
			}

		case statePrevEsc:
			state = stateNormal
			digits = digits[:0]
			switch ch {
			case 'a':
				out = append(out, 7)
			case 'b':
				out = append(out, 8)
			case 'c':
				if idx < len(in) {
					state = stateControlChar
				} else {
					out = append(out, '\\', 'c')
				}
			case 'e', 'E':
				out = append(out, 27)
			case 'f':
				out = append(out, 12)
			case 'n':
				out = append(out, 10)
			case 'r':
				out = append(out, 13)
			case 't':
				out = append(out, 9)
			case 'v':
				out = append(out, 11)
			case 'x':
				maxDigits, state = 2, stateHexDigit
			case 'u':
				maxDigits, state = 4, stateHexDigit
			case 'U':
				maxDigits, state = 8, stateHexDigit
			case '0', '1', '2', '3', '4', '5', '6', '7':
				maxDigits = 3
				digits = append(digits, ch)
				state = stateOctDigit
			case '\\':
				out = append(out, '\\')
			case '?':
				out = append(out, '?')
			case '"':
				out = append(out, '"')
			case '\'':
				out = append(out, '\'')
			default:
				out = append(out, '\\', ch)
			}
		}
	}
	return string(out)
}
