package setup

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"unicode/utf8"
)

const configLimit = 4 << 20

var (
	ErrConfigSize = errors.New("config exceeds 4194304 bytes; manual repair required")
	ErrGuardLost  = errors.New("config path or lock binding lost; stop and review the filesystem state manually")
)

type quotedError struct {
	text  string
	cause error
}

func (e quotedError) Error() string { return e.text }
func (e quotedError) Unwrap() error { return e.cause }

// QuotedCause hides raw control characters while keeping the original cause.
// Filesystem paths are quoted separately so even a rename is unambiguous.
func QuotedCause(err error) error {
	if err == nil {
		return nil
	}
	var text string
	switch e := err.(type) {
	case *os.PathError:
		text = fmt.Sprintf("%q %q: %s", e.Op, e.Path, QuotedCause(e.Err))
	case *os.LinkError:
		text = fmt.Sprintf("%q %q -> %q: %s", e.Op, e.Old, e.New, QuotedCause(e.Err))
	default:
		text = fmt.Sprintf("%q", err.Error())
	}
	return quotedError{text, err}
}

func absolute(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path && utf8.ValidString(path)
}

// ConfigPath applies precedence before validating the selected input; an
// invalid higher-priority value must not fall through to a different file.
func ConfigPath(lookup func(string) (string, bool)) (string, error) {
	for _, key := range []string{"HERDR_CONFIG_PATH", "XDG_CONFIG_HOME", "HOME"} {
		if base, ok := lookup(key); ok && base != "" {
			if !absolute(base) {
				return "", fmt.Errorf("%w: %s %q must be an absolute clean path", ErrUnsafePath, key, base)
			}
			switch key {
			case "XDG_CONFIG_HOME":
				return filepath.Join(base, "herdr", "config.toml"), nil
			case "HOME":
				return filepath.Join(base, ".config", "herdr", "config.toml"), nil
			}
			return base, nil
		}
	}
	return "", ErrUnsafePath
}

type directory struct {
	path string
	info os.FileInfo
}

// Target remembers the alias and the trusted physical chain across preview,
// confirmation and apply. It never switches to a newly resolved destination.
type Target struct {
	aliasDir, path string
	dirs           []directory // physical parent first, filesystem root last
}

func ResolveConfig(path string) (*Target, error) {
	if !absolute(path) || path == "/" || filepath.Base(path) == "wsb-setup.lock" {
		return nil, fmt.Errorf("%w: target %q", ErrUnsafePath, path)
	}
	alias := filepath.Dir(path)
	physical, err := filepath.EvalSymlinks(alias)
	if err != nil {
		return nil, fmt.Errorf("%w: config directory %q: %w", ErrUnsafePath, alias, QuotedCause(err))
	}
	t := &Target{aliasDir: alias, path: filepath.Join(physical, filepath.Base(path))}
	for path := physical; ; path = filepath.Dir(path) {
		t.dirs = append(t.dirs, directory{path: path})
		if path == "/" {
			break
		}
	}
	for i := len(t.dirs) - 1; i >= 0; i-- {
		d := &t.dirs[i]
		d.info, err = os.Lstat(d.path)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrUnsafePath, QuotedCause(err))
		}
		if !trustedDir(d.info) || i == 0 && !ownedConfigDir(d.info) {
			return nil, fmt.Errorf("%w: config directory %q", ErrUnsafePath, d.path)
		}
	}
	if err := t.check(); err != nil {
		return nil, err
	}
	return t, nil
}

func trustedDir(info os.FileInfo) bool {
	return info.IsDir() && ownerOK(info, true) && (info.Mode().Perm()&022 == 0 || info.Mode()&os.ModeSticky != 0)
}

func ownedConfigDir(info os.FileInfo) bool {
	return info.IsDir() && ownerOK(info, false) && info.Mode().Perm()&022 == 0
}

func ownerOK(info os.FileInfo, root bool) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && (stat.Uid == uint32(os.Geteuid()) || root && stat.Uid == 0)
}

func (t *Target) check() error {
	for i := len(t.dirs) - 1; i >= 0; i-- {
		d := t.dirs[i]
		info, err := os.Lstat(d.path)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrGuardLost, QuotedCause(err))
		}
		if !os.SameFile(d.info, info) || d.info.Mode() != info.Mode() || !trustedDir(info) || i == 0 && !ownedConfigDir(info) {
			return fmt.Errorf("%w: physical directory %q changed", ErrGuardLost, d.path)
		}
	}
	physical, err := filepath.EvalSymlinks(t.aliasDir)
	if err != nil {
		return fmt.Errorf("%w: alias directory %q: %w", ErrGuardLost, t.aliasDir, QuotedCause(err))
	}
	info, err := os.Stat(t.aliasDir)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrGuardLost, QuotedCause(err))
	}
	if physical != t.dirs[0].path || !os.SameFile(t.dirs[0].info, info) {
		return fmt.Errorf("%w: alias directory %q changed", ErrGuardLost, t.aliasDir)
	}
	return nil
}

func guardFile(info os.FileInfo) error {
	if info == nil || info.Mode() != info.Mode().Perm() || !ownerOK(info, false) || info.Mode().Perm()&022 != 0 || linkCount(info) != 1 {
		return ErrUnsafePath
	}
	return nil
}

func linkCount(info os.FileInfo) uint64 {
	return uint64(info.Sys().(*syscall.Stat_t).Nlink)
}

func sameSnapshot(before, after os.FileInfo) bool {
	return os.SameFile(before, after) && before.Mode() == after.Mode() && before.Size() == after.Size() && before.ModTime().Equal(after.ModTime())
}

// Read reads the physical target for preview without following a terminal
// symlink. A missing file in the pinned directory is distinct from drift.
func (t *Target) Read(ops Ops) ([]byte, os.FileInfo, error) {
	if err := t.check(); err != nil {
		return nil, nil, err
	}
	data, info, err := readSnapshot(t.path, ops)
	if check := t.check(); check != nil {
		return nil, nil, check
	}
	return data, info, err
}

func readSnapshot(path string, ops Ops) ([]byte, os.FileInfo, error) {
	before, err := ops.Lstat(path)
	if err != nil {
		return nil, nil, QuotedCause(err)
	}
	if err := guardFile(before); err != nil {
		return nil, nil, err
	}
	data, err := ops.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, fmt.Errorf("%w: %w", ErrDrift, QuotedCause(err))
		}
		return nil, nil, QuotedCause(err)
	}
	after, err := ops.Lstat(path)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", ErrDrift, QuotedCause(err))
	}
	if guardFile(after) != nil || !sameSnapshot(before, after) {
		return nil, nil, ErrDrift
	}
	return data, after, nil
}

func readConfig(path string) ([]byte, error) {
	before, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if err := guardFile(before); err != nil {
		return nil, err
	}
	return readBounded(path, before, openConfig)
}

func openConfig(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
}

func readBounded(path string, before os.FileInfo, open func(string) (*os.File, error)) ([]byte, error) {
	if before.Size() > configLimit {
		return nil, ErrConfigSize
	}
	f, err := open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if guardFile(opened) != nil || !os.SameFile(before, opened) {
		return nil, ErrDrift
	}
	if opened.Size() > configLimit {
		return nil, ErrConfigSize
	}
	if !sameSnapshot(before, opened) {
		return nil, ErrDrift
	}
	data, err := readAtMost(f)
	if err != nil {
		return nil, err
	}
	after, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) != before.Size() || guardFile(after) != nil || !sameSnapshot(opened, after) {
		return nil, ErrDrift
	}
	return data, nil
}

func readAtMost(r io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, configLimit+1))
	if err != nil {
		return nil, err
	}
	if len(data) > configLimit {
		return nil, ErrConfigSize
	}
	return data, nil
}
