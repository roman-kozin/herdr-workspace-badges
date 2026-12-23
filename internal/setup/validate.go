package setup

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

// ErrValidatorUnavailable is fail-closed: without a proven clean native run
// no config may be published.
var ErrValidatorUnavailable = errors.New("native validator unavailable or inconclusive; manual repair required")

const outputLimit = 64 << 10 // per stream, matching the plugin capture discipline

// TrustExecutable proves the binary is an absolute physical regular file owned
// by the current user or root with no group/other write access anywhere in its
// ancestor chain up to the root directory. Symlinks are resolved first; any
// weakness in the chain rejects the executable.
func TrustExecutable(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", ErrUnsafePath
	}
	physical, err := filepath.EvalSymlinks(path)
	if err != nil || !filepath.IsAbs(physical) {
		return "", ErrUnsafePath
	}
	for dir := physical; ; dir = filepath.Dir(dir) {
		info, err := os.Lstat(dir)
		if err != nil {
			return "", ErrUnsafePath
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		// No sticky or shared-root exception: any group/other-write ancestor
		// rejects the chain.
		if !ok || (stat.Uid != uint32(os.Geteuid()) && stat.Uid != 0) || info.Mode().Perm()&0o022 != 0 {
			return "", ErrUnsafePath
		}
		if dir == string(filepath.Separator) {
			break
		}
	}
	info, err := os.Lstat(physical)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return "", ErrUnsafePath
	}
	return physical, nil
}

// NativeValidator runs "herdr config check" (no extra arguments, never through
// a shell) against the exact physical path supplied by the caller. The cwd is
// a private empty directory; the config bytes are never copied. Success
// requires a clean exit 0, both streams under the cap and the same file still
// present; diagnostics, exit 1/2, kills, timeouts, overflow and replacement
// all fail closed and are never surfaced verbatim.
type NativeValidator struct {
	bin   string
	trust func(string) (string, error)
}

func NewNativeValidator(bin string) (*NativeValidator, error) {
	physical, err := TrustExecutable(bin)
	if err != nil {
		return nil, err
	}
	return &NativeValidator{bin: physical, trust: TrustExecutable}, nil
}

func (v *NativeValidator) ValidatePath(path string) error {
	if v.trust == nil || !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return ErrValidatorUnavailable
	}
	trustedBin, err := v.trust(v.bin)
	if err != nil {
		return ErrValidatorUnavailable
	}
	physical, err := filepath.EvalSymlinks(path)
	if err != nil || !filepath.IsAbs(physical) {
		return ErrValidatorUnavailable
	}
	before, err := os.Lstat(physical)
	if err != nil || !before.Mode().IsRegular() || before.Mode()&os.ModeSymlink != 0 {
		return ErrValidatorUnavailable
	}
	dir, err := os.MkdirTemp("", "wsb-validate-")
	if err != nil {
		return ErrValidatorUnavailable
	}
	defer os.RemoveAll(dir)
	if err := os.Chmod(dir, 0700); err != nil {
		return ErrValidatorUnavailable
	}
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, trustedBin, "config", "check")
	cmd.Dir = dir
	cmd.Env = []string{"HERDR_CONFIG_PATH=" + physical}
	cmd.Stdin = nil
	var stdout, stderr limitedBuffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err = cmd.Run()
	if errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		return ErrValidatorUnavailable
	}
	if stdout.over || stderr.over {
		return ErrValidatorUnavailable
	}
	exit, ok := exitCode(err)
	if !ok {
		return ErrValidatorUnavailable
	}
	switch exit {
	case 0:
	case 1: // the native validator ran cleanly and rejected the content
		return ErrInvalidTOML
	default: // usage errors, signals and anything else stay fail-closed
		return ErrValidatorUnavailable
	}
	after, err := os.Lstat(physical)
	if err != nil || !os.SameFile(before, after) || after.Mode().Perm() != before.Mode().Perm() {
		return ErrValidatorUnavailable
	}
	return nil
}

func exitCode(err error) (int, bool) {
	if err == nil {
		return 0, true
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), true
	}
	return 0, false
}

// limitedBuffer caps one stream. The buffer is a field, not an embedding:
// bytes.Buffer.ReadFrom would bypass Write and defeat the cap under io.Copy.
type limitedBuffer struct {
	buf  bytes.Buffer
	over bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > outputLimit {
		b.over = true
		return len(p), nil
	}
	return b.buf.Write(p)
}
