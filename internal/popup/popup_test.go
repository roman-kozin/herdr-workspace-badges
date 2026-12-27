package popup

import (
	"errors"
	"io"
	"math"
	"strings"
	"testing"

	"github.com/roman-kozin/herdr-workspace-badges/internal/badges"
)

func fixture() View {
	return View{Target: "target", Session: "private", Snapshot: badges.Snapshot{Complete: true, Session: "opaque", Workspaces: map[string]badges.Workspace{
		"target": {State: badges.AssignedRoot, Assignment: badges.Assignment{Slot: 1, Mode: badges.Pinned}},
		"other":  {State: badges.AssignedRoot, Assignment: badges.Assignment{Slot: 2, Mode: badges.Auto}},
		"locked": {State: badges.AssignedRoot, Assignment: badges.Assignment{Slot: 3, Mode: badges.Pinned}},
		"big":    {State: badges.AssignedRoot, Assignment: badges.Assignment{Slot: math.MaxInt, Mode: badges.Auto}},
	}}}
}

func TestSparseAndSafe(t *testing.T) {
	v := fixture()
	evil := "\x1b[2J\n\r\u202e" + strings.Repeat("a", 10000)
	v.Snapshot.Workspaces[evil] = badges.Workspace{State: badges.AssignedRoot, Assignment: badges.Assignment{Slot: 33, Mode: badges.Auto}}
	m, err := makeMenu(v)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.rows) != 38 || m.rows[32].change.Slot != 33 || m.rows[33].change.Slot != 34 || m.rows[34].change.Slot != math.MaxInt {
		t.Fatalf("unexpected sparse menu: %+v", m.rows)
	}
	if s := m.rows[32].text; len(s) > 200 || strings.ContainsAny(s, "\x1b\n\r\u202e") || !strings.Contains(s, "Blue 33") {
		t.Fatalf("unsafe text: %q", s)
	}
	if m.rows[2].change.Action != 0 || m.roots != 5 || m.pins != 2 {
		t.Fatal("wrong owner, availability or counts")
	}
	v.Snapshot.Complete = false
	if _, err := makeMenu(v); err == nil {
		t.Fatal("incomplete view accepted")
	}
}

func TestSafeUTF8Boundary(t *testing.T) {
	prefix := strings.Repeat("a", 38)
	for _, tc := range []struct{ input, want string }{
		{prefix + "éx", `"` + prefix + `\u00e9"...`},
		{prefix + "€x", `"` + prefix + `"...`},
		{prefix + "\x1b\nX", `"` + prefix + `\x1b\n"...`},
	} {
		if got := safe(tc.input); got != tc.want {
			t.Errorf("safe(%q) = %q; want %q", tc.input, got, tc.want)
		}
	}
}

type fakeTTY struct {
	keys                                   []string
	output                                 strings.Builder
	restored, reads                        int
	width, height                          int
	enterErr, restoreErr, sizeErr, readErr error
	short, noRestore                       bool
}

func (f *fakeTTY) Enter() (func() error, error) {
	if f.noRestore {
		return nil, f.enterErr
	}
	return func() error { f.restored++; return f.restoreErr }, f.enterErr
}
func (f *fakeTTY) Size() (int, int, error) { return f.width, f.height, f.sizeErr }
func (f *fakeTTY) ReadKey() (string, error) {
	f.reads++
	if f.readErr != nil {
		return "", f.readErr
	}
	if len(f.keys) == 0 {
		return "", io.EOF
	}
	k := f.keys[0]
	f.keys = f.keys[1:]
	if k == "resize" {
		f.width = 55
		return "", nil
	}
	if k == "shrink" {
		f.height = 1
		return "", nil
	}
	return k, nil
}
func (f *fakeTTY) Write(p []byte) (int, error) {
	if f.short {
		return 0, nil
	}
	return f.output.Write(p)
}

func TestChoices(t *testing.T) {
	for _, tt := range []struct {
		name string
		keys []string
		want badges.Change
		rest int
	}{
		{"pin", []string{"\r", "\r"}, badges.Change{Action: badges.Pin, Target: "target", Slot: 1}, 1},
		{"free", []string{"\x1b[6~", "\x1b[5~", "\x1b[B", "\x1b[B", "\x1b[B", "\r"}, badges.Change{Action: badges.Pin, Target: "target", Slot: 4}, 0},
		{"swap", []string{"\x1b[B", "\r", "resize", "y", "y"}, badges.Change{Action: badges.Swap, Target: "target", Slot: 2, Confirmed: true}, 1},
		{"swap defaults to cancel", []string{"\x1b[B", "\r", "\r", "y"}, badges.Change{}, 1},
		{"other pin unavailable", []string{"\x1b[B", "\x1b[B", "\r", "\x1b"}, badges.Change{}, 0},
		{"unpin", []string{"\x1b[F", "\x1b[A", "\x1b[A", "\r"}, badges.Change{Action: badges.Unpin, Target: "target"}, 0},
		{"reset", []string{"\x1b[F", "\x1b[A", "\r", "R", "E", "S", "E", "T", "\r", "\r"}, badges.Change{Action: badges.Reset, Confirmed: true}, 1},
		{"reset incomplete", []string{"\x1b[F", "\x1b[A", "\r", "R", "\r"}, badges.Change{}, 0},
		{"reset paste refused", []string{"\x1b[F", "\x1b[A", "\r", "RESET\r"}, badges.Change{}, 0},
		{"home and escape", []string{"\x1b[F", "\x1b[H", "\x1b"}, badges.Change{}, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeTTY{keys: tt.keys, width: 80, height: 15}
			v := fixture()
			got, err := Choose(f, v)
			if err != nil || got != tt.want || f.restored != 1 || len(f.keys) != tt.rest {
				t.Fatalf("got %+v, %v; restored %d, remaining %v", got, err, f.restored, f.keys)
			}
			if got.Action != 0 {
				if _, err := badges.Apply(v.Snapshot, v.Snapshot, got); err != nil {
					t.Fatal(err)
				}
			}
			if !strings.Contains(f.output.String(), "Any viewer") || strings.Contains(f.output.String(), "opaque") {
				t.Fatal("warning missing or opaque session leaked")
			}
			if got.Action == badges.Reset && !strings.Contains(f.output.String(), "Roots: 4 / Pins: 2") {
				t.Fatal("missing Reset counts")
			}
		})
	}
}

func TestRestoreContract(t *testing.T) {
	enterErr := errors.New("not a TTY")
	for _, f := range []*fakeTTY{{noRestore: true}, {noRestore: true, enterErr: enterErr}} {
		got, err := Choose(f, fixture())
		if err == nil || (f.enterErr != nil && !errors.Is(err, f.enterErr)) || got != (badges.Change{}) || f.reads != 0 || f.restored != 0 || f.output.Len() != 0 {
			t.Fatalf("missing restore: got %+v, %v; terminal %+v", got, err, f)
		}
	}
	readErr, restoreErr := errors.New("read failed"), errors.New("restore failed")
	f := &fakeTTY{width: 52, height: 12, readErr: readErr, restoreErr: restoreErr}
	got, err := Choose(f, fixture())
	if got != (badges.Change{}) || !errors.Is(err, readErr) || !errors.Is(err, restoreErr) || f.restored != 1 {
		t.Fatalf("combined failure: got %+v, %v; restored %d", got, err, f.restored)
	}
}

func TestTerminalSizeBoundary(t *testing.T) {
	for _, size := range [][2]int{{52, 12}, {51, 12}, {52, 11}} {
		f := &fakeTTY{width: size[0], height: size[1], keys: []string{"\r"}}
		got, err := Choose(f, fixture())
		valid := size == [2]int{52, 12}
		if (err == nil) != valid || (got.Action == badges.Pin) != valid || f.restored != 1 {
			t.Fatalf("size %v: got %+v, %v; restored %d", size, got, err, f.restored)
		}
	}
}

func TestTerminalFailures(t *testing.T) {
	boom := errors.New("terminal failure")
	for _, f := range []*fakeTTY{
		{enterErr: boom}, {sizeErr: boom}, {keys: []string{"shrink", "\r"}}, {readErr: boom}, {short: true}, {keys: []string{"\r"}, restoreErr: boom},
	} {
		f.width, f.height = 80, 15
		if got, err := Choose(f, fixture()); err == nil || got.Action != 0 || f.restored != 1 {
			t.Fatalf("choice %+v, error %v, restored %d", got, err, f.restored)
		}
	}
	f := &fakeTTY{width: 80, height: 15, keys: []string{"\x1b[F", "\x1b[A", "\r", "R"}}
	if got, err := Choose(f, fixture()); err != nil || got.Action != 0 || f.restored != 1 {
		t.Fatalf("EOF: got %+v, %v", got, err)
	}
}
