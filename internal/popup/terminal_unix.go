//go:build darwin || linux

package popup

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

const (
	escapeWait = 60 * time.Millisecond
	ioWait     = 10 * time.Millisecond
	outputWait = time.Second
)

type TTY struct {
	ctx           context.Context
	in, out       *os.File
	input, output int
	resize        <-chan os.Signal
}

func NewTTY(ctx context.Context, in, out *os.File, resize <-chan os.Signal) *TTY {
	return &TTY{ctx: ctx, in: in, out: out, resize: resize}
}

func ioctl[T any](fd int, request uintptr, value *T) error {
	for {
		_, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), request, uintptr(unsafe.Pointer(value)))
		if e == 0 {
			return nil
		}
		if e != syscall.EINTR {
			return e
		}
	}
}

func statusFlags(fd int, cmd, arg uintptr) (uintptr, error) {
	for {
		flags, _, e := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), cmd, arg)
		if e == 0 {
			return flags, nil
		}
		if e != syscall.EINTR {
			return 0, e
		}
	}
}

func (t *TTY) Enter() (func() error, error) {
	if err := t.ctx.Err(); err != nil {
		return nil, err
	}
	in, inErr := t.in.Stat()
	out, outErr := t.out.Stat()
	if inErr != nil || outErr != nil || !os.SameFile(in, out) {
		return nil, errors.New("Change Badge requires stdin and stdout on the same terminal")
	}
	t.input, t.output = int(t.in.Fd()), int(t.out.Fd())
	var saved, terminalOut syscall.Termios
	if ioctl(t.input, termGet, &saved) != nil || ioctl(t.output, termGet, &terminalOut) != nil {
		return nil, errors.New("Change Badge requires a terminal on stdin and stdout")
	}
	inFlags, err := statusFlags(t.input, syscall.F_GETFL, 0)
	if err != nil {
		return nil, err
	}
	outFlags, err := statusFlags(t.output, syscall.F_GETFL, 0)
	if err != nil {
		return nil, err
	}
	var paste, term, input, output bool
	restore := func() error {
		var errs error
		if paste {
			ctx, cancel := context.WithTimeout(context.Background(), outputWait)
			_, err := t.write(ctx, []byte("\x1b[?2004l"))
			cancel()
			errs = errors.Join(errs, err)
		}
		if term {
			errs = errors.Join(errs, flushTTYInput(t.input), ioctl(t.input, termSet, &saved))
		}
		if output {
			_, err := statusFlags(t.output, syscall.F_SETFL, outFlags)
			errs = errors.Join(errs, err)
		}
		if input {
			_, err := statusFlags(t.input, syscall.F_SETFL, inFlags)
			errs = errors.Join(errs, err)
		}
		return errs
	}
	input = true
	if _, err := statusFlags(t.input, syscall.F_SETFL, inFlags|syscall.O_NONBLOCK); err != nil {
		return restore, err
	}
	output = true
	if _, err := statusFlags(t.output, syscall.F_SETFL, outFlags|syscall.O_NONBLOCK); err != nil {
		return restore, err
	}
	raw := saved
	raw.Iflag &^= syscall.IGNBRK | syscall.BRKINT | syscall.PARMRK | syscall.ISTRIP | syscall.INLCR | syscall.IGNCR | syscall.ICRNL | syscall.IXON | syscall.IXOFF
	raw.Oflag &^= syscall.OPOST
	raw.Lflag &^= syscall.ECHO | syscall.ECHONL | syscall.ICANON | syscall.ISIG | syscall.IEXTEN
	raw.Cflag = raw.Cflag&^(syscall.CSIZE|syscall.PARENB) | syscall.CS8
	raw.Cc[syscall.VMIN], raw.Cc[syscall.VTIME] = 1, 0
	term = true
	if err := ioctl(t.input, termSet, &raw); err != nil {
		return restore, err
	}
	if err := flushTTYInput(t.input); err != nil {
		return restore, err
	}
	paste = true
	_, err = t.Write([]byte("\x1b[?2004h"))
	return restore, err
}

func (t *TTY) Size() (int, int, error) {
	var size struct{ rows, cols, x, y uint16 }
	err := ioctl(t.output, syscall.TIOCGWINSZ, &size)
	return int(size.cols), int(size.rows), err
}

func (t *TTY) Write(p []byte) (int, error) {
	ctx, cancel := context.WithTimeout(t.ctx, outputWait)
	defer cancel()
	return t.write(ctx, p)
}

func (t *TTY) write(ctx context.Context, p []byte) (int, error) {
	written := 0
	for written < len(p) {
		if err := ctx.Err(); err != nil {
			return written, err
		}
		n, err := syscall.Write(t.output, p[written:])
		if n > 0 {
			written += n
		}
		switch err {
		case nil:
			if n == 0 {
				return written, io.ErrShortWrite
			}
		case syscall.EINTR:
		case syscall.EAGAIN:
			wait := time.NewTimer(ioWait)
			select {
			case <-ctx.Done():
			case <-wait.C:
			}
			wait.Stop()
		default:
			return written, err
		}
	}
	return written, nil
}

var errKeyTimeout = errors.New("incomplete terminal escape sequence")

// A resize may interrupt idle input, never a sequence already in progress.
func (t *TTY) nextByte(until time.Time) (byte, error) {
	var buf [1]byte
	resize := t.resize
	if !until.IsZero() {
		resize = nil
	}
	for {
		if err := t.ctx.Err(); err != nil {
			return 0, err
		}
		select {
		case <-resize:
			return 0, nil
		default:
		}
		if !until.IsZero() && !time.Now().Before(until) {
			return 0, errKeyTimeout
		}
		n, err := syscall.Read(t.input, buf[:])
		switch err {
		case nil:
			if n == 0 {
				return 0, io.EOF
			}
			if buf[0] == 0 {
				return 0, io.EOF
			}
			return buf[0], nil
		case syscall.EINTR:
		case syscall.EAGAIN:
			wait := time.NewTimer(ioWait)
			select {
			case <-t.ctx.Done():
			case <-resize:
				wait.Stop()
				return 0, nil
			case <-wait.C:
			}
			wait.Stop()
		default:
			return 0, err
		}
	}
}

func (t *TTY) ReadKey() (string, error) { return readTTYKey(t.nextByte) }

var terminalKeys = [...]string{"\x1b[C", "\x1b[D", "\x1bOC", "\x1bOD", "\x1b[A", "\x1b[B", "\x1b[H", "\x1b[F", "\x1bOA", "\x1bOB", "\x1bOH", "\x1bOF", "\x1b[1~", "\x1b[4~", "\x1b[5~", "\x1b[6~", "\x1b[7~", "\x1b[8~"}

func readTTYKey(next func(time.Time) (byte, error)) (string, error) {
	b, err := next(time.Time{})
	if err != nil || b == 0 {
		return "", err
	}
	switch b {
	case 3, 4, 26:
		return "", io.EOF // Ctrl-C, Ctrl-D, Ctrl-Z.
	case 27:
		seq := "\x1b"
		until := time.Now().Add(escapeWait)
		for {
			b, err := next(until)
			if err == errKeyTimeout && len(seq) == 1 {
				return seq, nil
			}
			if err != nil {
				return "", err
			}
			seq += string(b)
			prefix := false
			for _, key := range terminalKeys {
				if key == seq {
					return key, nil
				}
				prefix = prefix || strings.HasPrefix(key, seq)
			}
			if !prefix {
				break
			}
		}
	default:
		if b == '\r' || b == '\n' || b == '\b' || b == '\x7f' || b >= ' ' && b <= '~' {
			return string(b), nil
		}
	}
	// Abort the whole picker, not just the prefix; a paste/OSC tail can
	// contain bytes that would otherwise confirm a pending choice.
	return "", errors.New("unsupported terminal input; Change Badge cancelled")
}
