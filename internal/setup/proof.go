package setup

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"syscall"
)

// ServerConfigPath uses the environment of the server's Action, not that of
// its caller. An explicit but unsafe selector must never become a fallback.
func ServerConfigPath(lookup func(string) (string, bool)) (string, error) {
	for _, key := range []string{"HERDR_CONFIG_PATH", "XDG_CONFIG_HOME", "HOME"} {
		if value, found := lookup(key); found {
			if !absolute(value) {
				return "", fmt.Errorf("%w: invalid %s selector", ErrUnsafePath, key)
			}
			return ConfigPath(func(k string) (string, bool) { return value, key == k })
		}
	}
	return "", ErrUnsafePath
}

// Proof binds the exact candidate to the physical target and the original
// bytes. It is not secret and it is not a filesystem CAS.
func (t *Target) Proof(info os.FileInfo, original, candidate []byte) (string, error) {
	if err := t.check(); err != nil {
		return "", err
	}
	type identity struct {
		Dev, Ino uint64
		Mode     os.FileMode
	}
	identify := func(info os.FileInfo) identity {
		stat := info.Sys().(*syscall.Stat_t)
		return identity{uint64(stat.Dev), uint64(stat.Ino), info.Mode()}
	}
	var file identity
	if info != nil {
		if err := guardFile(info); err != nil {
			return "", err
		}
		file = identify(info)
	}
	dirs := make([]identity, 0, len(t.dirs))
	for _, dir := range t.dirs {
		dirs = append(dirs, identify(dir.info))
	}
	data, err := json.Marshal(struct {
		Path, Alias         string
		Directories         []identity
		File                identity
		Original, Candidate [32]byte
	}{t.path, t.aliasDir, dirs, file, sha256.Sum256(original), sha256.Sum256(candidate)})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

// ReadSetup distinguishes a missing guarded file from a file that disappeared
// during the read. Empty existing files retain the manual Setup refusal.
func (t *Target) ReadSetup(ops Ops) ([]byte, os.FileInfo, error) {
	data, info, err := t.Read(ops)
	if errors.Is(err, os.ErrNotExist) && !errors.Is(err, ErrDrift) && !errors.Is(err, ErrGuardLost) {
		return nil, nil, nil
	}
	if err == nil && len(bytes.TrimSpace(data)) == 0 {
		return nil, nil, ErrInvalidTOML
	}
	return data, info, err
}
