package hook

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/roman-kozin/herdr-workspace-badges/internal/badges"
)

var popupSwap = badges.Change{Action: badges.Swap, Target: "a", Slot: 2, Confirmed: true}
var popupReset = badges.Change{Action: badges.Reset, Confirmed: true}

func popupFixture(t *testing.T) (*testAPI, PopupBinding) {
	t.Helper()
	a := resetFixture()
	a.ws[0]["label"] = "Boreal"
	a.ws[0]["tokens"] = tokens{stateKey: "2:auto", "wsb_02": "■"}
	a.ws[1]["tokens"].(tokens)["wsb_06"] = "■"
	a.ps[0]["tokens"] = tokens{"wsb_06": "■"}
	a.ps[2]["tokens"] = tokens{"wsb_02": "■"}
	a.focus = PopupTarget{"child", "child:t1", "pc"}
	socket := a.serve(t)["HERDR_SOCKET_PATH"]
	info, err := os.Lstat(socket)
	if err != nil {
		t.Fatal(err)
	}
	stat := info.Sys().(*syscall.Stat_t)
	return a, PopupBinding{Socket: socket, Dev: uint64(stat.Dev), Inode: uint64(stat.Ino), Peer: os.Getpid(), Target: a.focus, Root: "a", TargetRole: "linked", RootRole: "primary"}
}

func openPicker(t *testing.T, b PopupBinding) *PopupSession {
	t.Helper()
	p, v, err := OpenPopup(context.Background(), b.Socket, b, b.Target)
	if err != nil {
		t.Fatal(err)
	}
	if v.Labels["b"] != "Boreal" || len(v.Labels) != 1 {
		t.Fatalf("display-only labels: %+v", v.Labels)
	}
	if v.Target != "a" || v.Snapshot.Workspaces["a"].Assignment != (badges.Assignment{Slot: 6, Mode: badges.Pinned}) || v.Snapshot.Workspaces["child"].State != badges.NonRoot {
		t.Fatalf("unexpected view: %+v", v)
	}
	return p
}

func TestPopupLabelDisplayOnly(t *testing.T) {
	a, b := popupFixture(t)
	_, firstView, err := OpenPopup(context.Background(), b.Socket, b, b.Target)
	if err != nil {
		t.Fatal(err)
	}
	label := "\x1b[2J\nx\u202e"
	a.mu.Lock()
	a.ws[0]["label"] = label
	a.ws[1]["label"] = []string{"malformed optional label"}
	a.mu.Unlock()
	_, second, err := OpenPopup(context.Background(), b.Socket, b, b.Target)
	if err != nil || second.Labels["b"] != label || firstView.Labels["b"] != "Boreal" || len(second.Labels) != 1 || !reflect.DeepEqual(second.Snapshot, firstView.Snapshot) {
		t.Fatalf("labels %v: %v", second.Labels, err)
	}
	a.check(t, 0, -1, stateKey, "2:auto")
	refreshJournal(t, a)
}

func TestPopupCommitChoices(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		change                 badges.Change
		stateA, stateB, marker string
		journal                []string
	}{
		{"cancel", badges.Change{}, "6:pinned", "2:auto", "wsb_06", nil},
		{"no-op", badges.Change{Action: badges.Pin, Target: "a", Slot: 6}, "6:pinned", "2:auto", "wsb_06", nil},
		{"pin free", badges.Change{Action: badges.Pin, Target: "a", Slot: 7}, "7:pinned", "2:auto", "wsb_07", []string{"workspace.report_metadata", "pane.report_metadata", "pane.report_metadata"}},
		{"unpin", badges.Change{Action: badges.Unpin, Target: "a"}, "6:auto", "2:auto", "wsb_06", []string{"workspace.report_metadata"}},
		{"swap", popupSwap, "2:pinned", "6:auto", "wsb_02", []string{"workspace.report_metadata", "workspace.report_metadata", "pane.report_metadata", "pane.report_metadata", "pane.report_metadata"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b := popupFixture(t)
			p := openPicker(t, b)
			lockName := filepath.Join(filepath.Dir(b.Socket), "wsb-*.lock")
			if files, err := filepath.Glob(lockName); err != nil || len(files) != 0 {
				t.Fatalf("lock before choice: %v, %v", files, err)
			}
			changed, err := p.Apply(context.Background(), tc.change)
			if err != nil || changed != (len(tc.journal) > 0) {
				t.Fatalf("changed=%t err=%v", changed, err)
			}
			if changed, err = p.Apply(context.Background(), popupReset); changed || !errors.Is(err, errStale) {
				t.Fatalf("replayed choice: %t %v", changed, err)
			}
			a.check(t, 1, -1, stateKey, tc.stateA)
			a.check(t, 0, -1, stateKey, tc.stateB)
			a.check(t, 0, 1, tc.marker, "■")
			a.check(t, 0, 1, "foreign", "pane")
			a.check(t, 1, -1, "foreign", "root")
			refreshJournal(t, a, tc.journal...)
		})
	}
}

func TestPopupRejectsDrift(t *testing.T) {
	for _, name := range []string{"context", "socket", "inode", "peer", "wrong root", "wrong projection", "intent target", "focus before lock", "focus before patch", "foreign read set", "linked role"} {
		t.Run(name, func(t *testing.T) {
			a, b := popupFixture(t)
			socket, opened := b.Socket, b.Target
			switch name {
			case "context":
				opened.Tab = "other"
			case "socket":
				socket += ".other"
			case "inode":
				b.Inode++
			case "peer":
				b.Peer++
			case "wrong root":
				b.Root = "b"
			case "wrong projection":
				a.mu.Lock()
				a.ps[1]["tokens"] = tokens{"wsb_02": "■"}
				a.mu.Unlock()
			}
			p, _, err := OpenPopup(context.Background(), socket, b, opened)
			switch name {
			case "context", "socket", "inode", "peer", "wrong root", "wrong projection":
				if err == nil || p != nil {
					t.Fatal("invalid entry accepted")
				}
			default:
				if err != nil {
					t.Fatal(err)
				}
				choice := popupSwap
				a.mu.Lock()
				switch name {
				case "intent target":
					choice.Target = "b"
				case "focus before lock":
					a.focus = PopupTarget{"b", "b:t1", "pb"}
				case "focus before patch":
					a.intercept = func(a *testAPI, method string, _ obj) (any, bool) {
						if method == "session.snapshot" && a.calls == 3 {
							a.focus = PopupTarget{"b", "b:t1", "pb"}
						}
						return nil, false
					}
				case "foreign read set":
					a.ws[0]["tokens"].(tokens)["foreign"] = "changed"
					choice = popupReset
				case "linked role":
					tree(a.ws[2], "different", true)
				}
				a.mu.Unlock()
				if changed, err := p.Apply(context.Background(), choice); changed || !errors.Is(err, errStale) {
					t.Fatalf("got %t %v", changed, err)
				}
			}
			refreshJournal(t, a)
		})
	}
}

func TestPopupSwapResetCompete(t *testing.T) {
	for _, tc := range []struct {
		name          string
		first, second badges.Change
		want          string
	}{
		{"swap first", popupSwap, popupReset, "2:pinned"}, {"reset first", popupReset, popupSwap, "1:auto"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b := popupFixture(t)
			first, second := openPicker(t, b), openPicker(t, b)
			entered, release := make(chan struct{}), make(chan struct{})
			defer func() {
				select {
				case <-release:
				default:
					close(release)
				}
			}()
			a.mu.Lock()
			a.intercept = func(a *testAPI, method string, _ obj) (any, bool) {
				if method == "workspace.report_metadata" && a.writes == 1 {
					close(entered)
					<-release
				}
				return nil, false
			}
			a.mu.Unlock()
			type result struct {
				changed bool
				err     error
			}
			run := func(p *PopupSession, c badges.Change) <-chan result {
				done := make(chan result, 1)
				go func() { changed, err := p.Apply(context.Background(), c); done <- result{changed, err} }()
				return done
			}
			one := run(first, tc.first)
			select {
			case <-entered:
			case r := <-one:
				t.Fatalf("first exited without writing: %+v", r)
			case <-time.After(4 * time.Second):
				t.Fatal("first did not reach writer")
			}
			wait, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			held, err := lock(wait, filepath.Dir(b.Socket), b.Socket)
			cancel()
			if err == nil {
				held.Close()
				t.Fatal("writer did not hold common lock")
			}
			two := run(second, tc.second)
			close(release)
			if r := <-one; !r.changed || r.err != nil {
				t.Fatalf("first: %+v", r)
			}
			if r := <-two; r.changed || !errors.Is(r.err, errStale) {
				t.Fatalf("second: %+v", r)
			}
			a.check(t, 1, -1, stateKey, tc.want)
			if tc.first.Action == badges.Swap {
				refreshJournal(t, a, "workspace.report_metadata", "workspace.report_metadata", "pane.report_metadata", "pane.report_metadata", "pane.report_metadata")
			} else {
				refreshJournal(t, a, "workspace.report_metadata", "pane.report_metadata", "pane.report_metadata")
			}
		})
	}
}

func TestPopupPartialWrite(t *testing.T) {
	a, b := popupFixture(t)
	p := openPicker(t, b)
	a.mu.Lock()
	a.intercept = func(a *testAPI, method string, _ obj) (any, bool) {
		if method == "workspace.report_metadata" && a.writes == 2 {
			return "test_rejection", true
		}
		return nil, false
	}
	a.mu.Unlock()
	if changed, err := p.Apply(context.Background(), popupSwap); changed || err == nil || !strings.Contains(err.Error(), "outcome may be partial or unknown") || !strings.Contains(err.Error(), "state reread, no rollback") {
		t.Fatalf("got %t %v", changed, err)
	}
	a.check(t, 1, -1, stateKey, "2:pinned")
	a.check(t, 0, -1, stateKey, "2:auto")
	refreshJournal(t, a, "workspace.report_metadata", "workspace.report_metadata")
}
