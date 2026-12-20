package doctor

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"time"
	"unicode/utf8"
)

const fileLimit = 1 << 20

// File reports on the release config selected by the invocation environment,
// not on the config actually loaded by the peer. The child exits even if a
// filesystem operation (including a metadata lookup) stalls in the kernel.
func File(lookup func(string) (string, bool)) ([]Finding, string) {
	path := configPath(lookup)
	type result struct {
		data    []byte
		problem string
	}
	done := make(chan result, 1)
	go func() { data, problem := readConfig(path); done <- result{data, problem} }()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case r := <-done:
		if r.problem != "" {
			return nil, r.problem
		}
		return CheckTOML(r.data), ""
	case <-timer.C:
		return nil, "unavailable"
	}
}

func configPath(lookup func(string) (string, bool)) string {
	if path, ok := lookup("HERDR_CONFIG_PATH"); ok {
		return path
	}
	if dir, ok := lookup("XDG_CONFIG_HOME"); ok {
		if !safeAbsolute(dir) {
			return ""
		}
		return filepath.Join(dir, "herdr", "config.toml")
	}
	if home, ok := lookup("HOME"); ok {
		if !safeAbsolute(home) {
			return ""
		}
		return filepath.Join(home, ".config", "herdr", "config.toml")
	}
	if dir, ok := lookup("TMPDIR"); ok {
		if !safeAbsolute(dir) {
			return ""
		}
		return filepath.Join(dir, "herdr", "config.toml")
	}
	if runtime.GOOS == "linux" {
		return "/tmp/herdr/config.toml"
	}
	// Darwin's Rust fallback is platform-derived, not Go's /tmp. Require
	// the caller to identify the file when the environment doesn't.
	return ""
}

func safeAbsolute(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path && utf8.ValidString(path)
}

func safeOwner(info os.FileInfo, root bool) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && (stat.Uid == uint32(os.Geteuid()) || root && stat.Uid == 0)
}

func configStat(path string) (os.FileInfo, string) {
	if !safeAbsolute(path) || path == "/" {
		return nil, "unavailable"
	}
	// Walk top down: a missing descendant of an unsafe ancestor isn't an
	// absent config in a trusted directory.
	var dirs []string
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		dirs = append(dirs, dir)
		if dir == "/" {
			break
		}
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		info, err := os.Lstat(dirs[i])
		if errors.Is(err, os.ErrNotExist) {
			return nil, "missing"
		}
		if err != nil || !info.IsDir() || !safeOwner(info, true) || info.Mode().Perm()&022 != 0 && info.Mode()&os.ModeSticky == 0 {
			return nil, "unavailable"
		}
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, "missing"
	}
	if err != nil || !info.Mode().IsRegular() || !safeOwner(info, false) || info.Mode().Perm()&022 != 0 || info.Sys().(*syscall.Stat_t).Nlink != 1 {
		return nil, "unavailable"
	}
	return info, ""
}

func readConfig(path string) ([]byte, string) {
	before, problem := configStat(path)
	if problem != "" {
		return nil, problem
	}
	if before.Size() > fileLimit {
		return nil, "unavailable"
	}
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, "unavailable"
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	same := func(a os.FileInfo) bool {
		return os.SameFile(a, before) && a.Mode() == before.Mode() && a.Size() == before.Size() && a.ModTime().Equal(before.ModTime()) && changeTime(a.Sys().(*syscall.Stat_t)) == changeTime(before.Sys().(*syscall.Stat_t)) && safeOwner(a, false) && a.Sys().(*syscall.Stat_t).Nlink == 1
	}
	opened, err := f.Stat()
	if err != nil || !same(opened) {
		return nil, "unavailable"
	}
	data, err := io.ReadAll(io.LimitReader(f, fileLimit+1))
	if err != nil || len(data) > fileLimit || int64(len(data)) != before.Size() {
		return nil, "unavailable"
	}
	after, problem := configStat(path)
	if problem != "" || !same(after) {
		return nil, "unavailable"
	}
	return data, ""
}
