//go:build darwin || linux

package popup

import (
	"context"
	"errors"
	"io"
	"os"
	"syscall"
	"testing"
	"time"
)

func TestTTYKeyFraming(t *testing.T) {
	for _, tc := range []struct {
		name, input, want string
		end               error
		reads             int
		fail              bool
	}{
		{"Esc", "\x1b", "\x1b", errKeyTimeout, 2, false},
		{"CSI then Enter", "\x1b[A\r", "\x1b[A", nil, 3, false},
		{"SS3", "\x1bOB", "\x1bOB", nil, 3, false},
		{"Left", "\x1b[D", "\x1b[D", nil, 3, false},
		{"Right SS3", "\x1bOC", "\x1bOC", nil, 3, false},
		{"Page Down", "\x1b[6~", "\x1b[6~", nil, 4, false},
		{"paste cannot confirm", "\x1b[200~RESET\r", "", nil, 3, true},
		{"OSC cannot confirm", "\x1b]y\r", "", nil, 2, true},
		{"Alt-confirm rejected", "\x1by", "", nil, 2, true},
		{"malformed CSI cannot confirm", "\x1b[;y", "", nil, 3, true},
		{"truncated CSI", "\x1b[", "", errKeyTimeout, 3, true},
		{"EOF in CSI", "\x1b[", "", io.EOF, 3, true},
		{"resize", "", "", nil, 1, false},
		{"signal while framing", "\x1b[", "", context.Canceled, 3, true},
		{"Ctrl-D", "\x04", "", nil, 1, true},
		{"8-bit CSI cannot confirm", "\x9by", "", nil, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads := 0
			key, err := readTTYKey(func(until time.Time) (byte, error) {
				if until.IsZero() != (reads == 0) {
					t.Fatalf("escape deadline wrong on read %d", reads)
				}
				reads++
				if reads > len(tc.input) {
					return 0, tc.end
				}
				return tc.input[reads-1], nil
			})
			if reads != tc.reads || key != tc.want || (err != nil) != tc.fail {
				t.Fatalf("key=%q err=%v reads=%d", key, err, reads)
			}
		})
	}
}

func TestTTYNonTerminalAndIO(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resize := make(chan os.Signal, 1)
	tty := NewTTY(ctx, r, w, resize)
	if restore, err := tty.Enter(); restore != nil || err == nil {
		t.Fatal("pipe accepted as a terminal")
	}
	tty.input, tty.output = int(r.Fd()), int(w.Fd())
	resize <- syscall.SIGWINCH
	if key, err := tty.ReadKey(); key != "" || err != nil {
		t.Fatalf("resize: %q %v", key, err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := tty.ReadKey(); !errors.Is(err, io.EOF) {
		t.Fatalf("EOF: %v", err)
	}
	if _, err := tty.Write([]byte("frame")); !errors.Is(err, syscall.EBADF) {
		t.Fatalf("output: %v", err)
	}
	cancel()
	if _, err := tty.ReadKey(); !errors.Is(err, context.Canceled) {
		t.Fatalf("signal context: %v", err)
	}
	if _, err := tty.Write([]byte("frame")); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled output: %v", err)
	}
}
