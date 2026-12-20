package doctor

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestConfigSelection(t *testing.T) {
	env := map[string]string{"HOME": "/home/reader", "XDG_CONFIG_HOME": "/config", "HERDR_CONFIG_PATH": "relative"}
	lookup := func(k string) (string, bool) { v, ok := env[k]; return v, ok }
	for _, step := range []struct{ want, remove string }{
		{"relative", "HERDR_CONFIG_PATH"}, {"/config/herdr/config.toml", "XDG_CONFIG_HOME"},
		{"/home/reader/.config/herdr/config.toml", "HOME"},
	} {
		if got := configPath(lookup); got != step.want {
			t.Fatalf("got %q, want %q", got, step.want)
		}
		delete(env, step.remove)
	}
	env["HOME"] = "/home/reader"
	env["HERDR_CONFIG_PATH"] = ""
	if configPath(lookup) != "" {
		t.Fatal("empty override selected a fallback")
	}
}

func TestReadConfigRefusals(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "file")
	if _, got := readConfig(path); got != "missing" {
		t.Fatal(got)
	}
	if err := os.WriteFile(path, []byte("[ui]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if data, got := readConfig(path); got != "" || string(data) != "[ui]\n" {
		t.Fatal(got)
	}
	for _, kind := range []string{"symlink", "fifo", "directory", "hardlink", "oversized", "mode", "unsafe ancestor"} {
		t.Run(kind, func(t *testing.T) {
			name := filepath.Join(dir, kind)
			var err error
			switch kind {
			case "symlink":
				err = os.Symlink(path, name)
			case "fifo":
				err = syscall.Mkfifo(name, 0600)
			case "directory":
				err = os.Mkdir(name, 0700)
			case "hardlink":
				err = os.Link(path, name)
			case "oversized":
				err = os.WriteFile(name, []byte(strings.Repeat("a", fileLimit+1)), 0600)
			case "unsafe ancestor":
				if err := os.Mkdir(name, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(name, 0777); err != nil {
					t.Fatal(err)
				}
				name = filepath.Join(name, "config.toml")
				err = os.WriteFile(name, nil, 0600)
			case "mode":
				err = os.WriteFile(name, nil, 0600)
				if err == nil {
					err = os.Chmod(name, 0620)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if data, got := readConfig(name); got != "unavailable" || data != nil {
				t.Fatalf("accepted unsafe %s", kind)
			}
		})
	}
}
