// Writing remote control escape codes to the controlling terminal.

package main

import (
	"errors"
	"io"
	"os"
	"syscall"
)

// ttyWriter writes to /dev/tty, falling back to stdout when the process has no
// controlling terminal (for example when run from a daemon).
type ttyWriter struct {
	file     *os.File
	fallback io.Writer
}

func openTTY() *ttyWriter {
	f, err := os.OpenFile("/dev/tty", os.O_WRONLY|syscall.O_NOCTTY, 0)
	if err != nil {
		return &ttyWriter{fallback: os.Stdout}
	}
	return &ttyWriter{file: f}
}

func (t *ttyWriter) Close() error {
	if t.file != nil {
		return t.file.Close()
	}
	return nil
}

func (t *ttyWriter) write(data []byte) error {
	if t.file != nil {
		err := writeAll(t.file, data)
		if err == nil {
			return nil
		}
		// Fall through to stdout, like the Python version did.
	}
	if t.fallback == nil {
		return errors.New("no controlling terminal available")
	}
	return writeAll(t.fallback, data)
}

// tmuxWrap wraps a DCS sequence in tmux's passthrough DCS so that tmux
// forwards it to the outer terminal instead of swallowing it.
func tmuxWrap(data []byte) []byte {
	out := make([]byte, 0, len(data)+16)
	out = append(out, "\x1bPtmux;"...)
	for _, b := range data {
		if b == 0x1b {
			out = append(out, 0x1b)
		}
		out = append(out, b)
	}
	return append(out, 0x1b, '\\')
}

func inTmux() bool {
	return os.Getenv("TMUX") != ""
}
