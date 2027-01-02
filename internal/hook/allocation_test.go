package hook

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/roman-kozin/herdr-workspace-badges/internal/badges"
)

func TestAllocationFile(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.toml")
	if mode, err := readAllocation(dir); mode || err != nil {
		t.Fatalf("absent: %v %v", mode, err)
	}
	if _, err := readAllocation(filepath.Join(dir, "missing")); err != errAllocation {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		data                string
		sequential, invalid bool
	}{
		{"# empty\n", false, false}, {`allocation = "random"`, false, false}, {`allocation = "sequential"`, true, false},
		{`allocation = "other"`, false, true}, {`allocation = 1`, false, true}, {`typo = true`, false, true},
		{"allocation = 'random'\nallocation = 'sequential'", false, true},
		{`Allocation = "sequential"`, false, true}, {"allocation = 'random'\nAllocation = 'sequential'", false, true},
		{strings.Repeat(" ", allocationLimit), false, false}, {"[", false, true}, {strings.Repeat(" ", allocationLimit+1), false, true},
	} {
		if err := os.WriteFile(path, []byte(tc.data), 0600); err != nil {
			t.Fatal(err)
		}
		mode, err := readAllocation(dir)
		if mode != tc.sequential || (err == errAllocation) != tc.invalid || err != nil && err != errAllocation {
			t.Fatalf("mode=%v error=%v for case length %d", mode, err, len(tc.data))
		}
	}
	if err := os.WriteFile(path, []byte("allocation = 'random'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, unsafe := range []string{path, dir} {
		if err := os.Chmod(unsafe, 0770); err != nil {
			t.Fatal(err)
		}
		_, err := readAllocation(dir)
		if restore := os.Chmod(unsafe, 0700); restore != nil {
			t.Fatal(restore)
		}
		if err != errAllocation {
			t.Fatalf("unsafe permissions: %v", err)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readAllocation(dir); err != errAllocation {
		t.Fatalf("FIFO: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing", path); err != nil {
		t.Fatal(err)
	}
	if _, err := readAllocation(dir); err != errAllocation {
		t.Fatalf("symlink: %v", err)
	}
}

func TestAllocationRejectsTruncateBeforeOpen(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(file, []byte(`allocation = "sequential"`), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = readAllocationWithOpen(dir, func(path string) (*os.File, error) {
		if err := os.Truncate(path, 0); err != nil {
			t.Fatal(err)
		}
		return os.Open(path)
	})
	if !errors.Is(err, errAllocation) {
		t.Fatalf("truncated file: %v", err)
	}
}

func TestManagedRefreshAndResetPolicyDrift(t *testing.T) {
	a := &testAPI{ws: []obj{ws("a", 0, nil), ws("b", 0, nil)}, ps: []obj{}}
	env := a.serve(t)
	file := filepath.Join(env["HERDR_PLUGIN_CONFIG_DIR"], "config.toml")
	if err := os.WriteFile(file, []byte(`allocation = "sequential"`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := Refresh(context.Background(), env["HERDR_SOCKET_PATH"], os.Getpid(), lookup(env)); err != nil {
		t.Fatal(err)
	}
	a.check(t, 0, -1, stateKey, "1:auto")
	a.check(t, 1, -1, stateKey, "2:auto")
	b, binding := popupFixture(t)
	picker := openPicker(t, binding)
	picker.endpoint.allocation = managedAllocation(lookup(env))
	if err := os.WriteFile(file, []byte(`allocation = "random"`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := picker.Apply(context.Background(), popupReset, true); !errors.Is(err, errStale) {
		t.Fatalf("Reset drift: %v", err)
	}
	refreshJournal(t, b)
	for _, data := range []string{`allocation = "invalid"`, `allocation = "sequential"`} {
		picker := openPicker(t, binding)
		picker.endpoint.allocation = managedAllocation(lookup(env))
		if err := os.WriteFile(file, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		changed, err := picker.Apply(context.Background(), popupReset, true)
		if strings.Contains(data, "invalid") {
			if changed || !errors.Is(err, errAllocation) {
				t.Fatalf("invalid after consent: %v %v", changed, err)
			}
			refreshJournal(t, b)
		} else {
			if !changed || err != nil {
				t.Fatalf("sequential Reset: %v %v", changed, err)
			}
			b.check(t, 1, -1, stateKey, "1:auto")
			b.check(t, 0, -1, stateKey, "2:auto")
		}
	}
}

func TestStartupAllocationErrorAndRecovery(t *testing.T) {
	a := &testAPI{ws: []obj{ws("a", 0, nil), ws("b", 0, nil)}, ps: []obj{}}
	env := a.serve(t)
	file := filepath.Join(env["HERDR_PLUGIN_CONFIG_DIR"], "config.toml")
	if err := os.WriteFile(file, []byte(`Allocation = "sequential"`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := startup(env); !errors.Is(err, errAllocation) {
		t.Fatalf("invalid startup: %v", err)
	}
	refreshJournal(t, a)
	if err := os.WriteFile(file, []byte(`allocation = "sequential"`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := startup(env); err != nil {
		t.Fatal(err)
	}
	a.check(t, 0, -1, stateKey, "1:auto")
	a.check(t, 1, -1, stateKey, "2:auto")
}

func TestAllocationOnlyWhenNeeded(t *testing.T) {
	s := snapshot{spaces: map[string]space{"a": {ID: "a", Tokens: tokens{stateKey: "1:pinned", "wsb_01": "■"}}}}
	reads := 0
	invalid := func() (bool, error) { reads++; return false, errAllocation }
	for _, change := range []badges.Change{{Action: badges.Reconcile}, {Action: badges.Unpin, Target: "a"}} {
		if _, warn := planWithChoice(s, nil, change, nil, invalid); warn || reads != 0 {
			t.Fatal("policy read without allocation")
		}
	}
	s.spaces["b"] = space{ID: "b"}
	if p, warn := planWithChoice(s, nil, badges.Change{Action: badges.Reconcile}, nil, invalid); !warn || len(p) != 0 || reads != 1 {
		t.Fatal("invalid policy allowed allocation")
	}
	p, warn := planWithChoice(s, nil, badges.Change{Action: badges.Reconcile}, nil, func() (bool, error) { return true, nil })
	if warn || len(p) != 1 || *p[0].changes[stateKey] != "2:auto" {
		t.Fatalf("sequential plan: %v %v", p, warn)
	}
}
