package hook

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/pelletier/go-toml/v2"
)

const allocationLimit = 16 << 10

var errAllocation = errors.New("allocation config unavailable or invalid; check plugin config.toml")

type allocationLoader func() (bool, error)

func managedAllocation(env func(string) string) allocationLoader {
	return func() (bool, error) { return readAllocation(env("HERDR_PLUGIN_CONFIG_DIR")) }
}

func readAllocation(dir string) (bool, error) {
	return readAllocationWithOpen(dir, func(path string) (*os.File, error) {
		return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	})
}

func sameAllocationFile(a, b os.FileInfo) bool {
	return os.SameFile(a, b) && a.Mode() == b.Mode() && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

func readAllocationWithOpen(dir string, open func(string) (*os.File, error)) (bool, error) {
	before, err := securePath(dir, os.ModeDir)
	if err != nil {
		return false, errAllocation
	}
	root, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return false, errAllocation
	}
	defer root.Close()
	current, err := root.Stat()
	if err != nil || !os.SameFile(before, current) {
		return false, errAllocation
	}
	stable := func() bool {
		now, err := securePath(dir, os.ModeDir)
		return err == nil && os.SameFile(before, now)
	}
	path := filepath.Join(dir, "config.toml")
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) && stable() {
		return false, nil
	}
	if err != nil || !info.Mode().IsRegular() || !owned(info, false) || info.Mode().Perm()&022 != 0 || info.Size() > allocationLimit {
		return false, errAllocation
	}
	f, err := open(path)
	if err != nil {
		return false, errAllocation
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !sameAllocationFile(info, opened) || !opened.Mode().IsRegular() || !owned(opened, false) || opened.Mode().Perm()&022 != 0 {
		return false, errAllocation
	}
	data, err := io.ReadAll(io.LimitReader(f, allocationLimit+1))
	if err != nil || len(data) > allocationLimit || int64(len(data)) != opened.Size() {
		return false, errAllocation
	}
	after, err := os.Lstat(path)
	if err != nil || !stable() || !sameAllocationFile(opened, after) || !owned(after, false) {
		return false, errAllocation
	}
	var config map[string]any
	if toml.Unmarshal(data, &config) != nil || len(config) > 1 {
		return false, errAllocation
	}
	if len(config) == 0 {
		return false, nil
	}
	mode, ok := config["allocation"].(string)
	if ok && (mode == "random" || mode == "sequential") {
		return mode == "sequential", nil
	}
	return false, errAllocation
}
