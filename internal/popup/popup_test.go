package popup

import (
	"errors"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/roman-kozin/herdr-workspace-badges/internal/badges"
)

func fixture() View {
	return View{Target: "target", Session: "private", Snapshot: badges.Snapshot{Complete: true, Session: "opaque", Workspaces: map[string]badges.Workspace{
		"target": {State: badges.AssignedRoot, Assignment: badges.Assignment{Slot: 6, Mode: badges.Pinned}},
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
	if len(m.rows) != 35 || m.rows[32].change.Slot != 33 || m.rows[33].change.Slot != 34 || m.rows[34].change.Slot != math.MaxInt {
		t.Fatalf("unexpected sparse menu: %+v", m.rows)
	}
	if describe(m.rows[32].change.Slot) != "Blue 33" {
		t.Fatal("untrusted name changed")
	}
	if m.rows[2].change.Action != 0 || m.roots != 5 || m.pins != 2 {
		t.Fatal("wrong owner, availability or counts")
	}
	v.Snapshot.Complete = false
	if _, err := makeMenu(v); err == nil {
		t.Fatal("incomplete view accepted")
	}
}

func TestLabelsSanitize(t *testing.T) {
	for _, s := range []string{"Boreal", "✓ Safe", "  Alpha  "} {
		if safeLabel(s) != strings.TrimSpace(s) {
			t.Fatal(s)
		}
	}
	for _, s := range []string{"x\x1b[2J", "x\n", "x\r", "x\u202e", "x\t", "x\u0301", "x\ufeff", "x\ufffd", string([]byte{0xff}), " \t"} {
		if safeLabel(s) != "" {
			t.Fatalf("accepted unsafe label %q", s)
		}
	}
	v := fixture()
	v.Labels = map[string]string{"target": "Σ", "other": "ς", "big": "LOCKED"}
	m, err := makeMenu(v)
	if err != nil || len(m.names) != 0 {
		t.Fatalf("labels %+v: %v", m.names, err)
	}
}

func TestGridFrame(t *testing.T) {
	v := fixture()
	v.Labels = map[string]string{"target": "Atlas", "other": "Boreal\x1b[2J", "big": strings.Repeat("界", 40)}
	f := &fakeTTY{width: 52, height: 12, keys: []string{"\x1b"}}
	if got, err := Choose(f, v); err != nil || got != (badges.Change{}) {
		t.Fatalf("got %+v, %v", got, err)
	}
	sgr := regexp.MustCompile(`\x1b\[38;2;[0-9]+;[0-9]+;[0-9]+m([■▲◆▮]|[0-9]+)\x1b\[0m`)
	body := strings.TrimPrefix(f.output.String(), "\x1b[H\x1b[2J")
	lines := strings.Split(body, "\r\n")
	if len(lines) != 11 || strings.Count(body, "Atlas") != 1 || !strings.Contains(lines[0], "Pinned") {
		t.Fatalf("bad page: %q", lines)
	}
	if lines[1] != "Shared tab: other viewers can also confirm" || lines[10] != "↑↓←→ Move   Enter Select   Esc Close" ||
		lines[8] != "    [ Unpin current badge ]" || lines[9] != "    [ Reset session badges… ]" {
		t.Fatalf("bad help or action rows: %q", lines)
	}
	for i, line := range lines[2:6] {
		marks := sgr.FindAllStringSubmatch(line, -1)
		// Slot 1 is unselected, so its cell starts with one space after the centered margin.
		if len(marks) != 8 || len(line)-len(strings.TrimLeft(line, " ")) != 11 {
			t.Fatalf("row %d: %q", i, line)
		}
		for j, mark := range marks {
			if mark[0] != colored(i*8+j+1) || mark[1] != []string{"■", "▲", "◆", "▮"}[i] {
				t.Fatalf("cell %d,%d: %q", i, j, mark)
			}
		}
	}
	plain := sgr.ReplaceAllString(body, "$1")
	if strings.ContainsRune(plain, '\x1b') || !strings.Contains(plain, "[■]") ||
		!strings.Contains(lines[6], colored(33)) || lines[7] != "Pink square · Current" || strings.Count(plain, "[■]") != 1 {
		t.Fatalf("bad selection or escape: %q", plain)
	}
	t.Log("\n" + strings.ReplaceAll(plain, "\r\n", "\n"))

	for _, tc := range []struct{ key, detail string }{
		{"\x1b[F", strconv.Itoa(math.MaxInt) + " · Swap with big"},
		{"\x1b[6~", "Blue 33 · Available"},
		{"\x1b[D", "Yellow square · Available"},
	} {
		f = &fakeTTY{width: 52, height: 12, keys: []string{tc.key, "\x1b"}}
		if _, err := Choose(f, v); err != nil || !strings.Contains(f.output.String(), tc.detail) {
			t.Fatalf("key %q: %v, %q", tc.key, err, f.output.String())
		}
	}
	// The selected foreign row must show the right status without throwing
	// control bytes or a wide, overlong label at the terminal.
	f = &fakeTTY{width: 52, height: 12, keys: []string{"\x1b[H", "\x1b[C", "\x1b[C", "\x1b"}}
	if _, err := Choose(f, v); err != nil || !strings.Contains(f.output.String(), "Green square · Swap with other") ||
		!strings.Contains(f.output.String(), "Orange square · Pinned by locked") || strings.Contains(f.output.String(), "Boreal") {
		t.Fatalf("unsafe or wrong label: %v; %q", err, f.output.String())
	}
}

func TestUnifiedGridSizesAndResize(t *testing.T) {
	v := fixture()
	for i := 34; i <= 42; i++ {
		v.Snapshot.Workspaces[strconv.Itoa(i)] = badges.Workspace{State: badges.AssignedRoot, Assignment: badges.Assignment{Slot: i, Mode: badges.Auto}}
	}
	want := badges.Change{Action: badges.Pin, Target: v.Target, Slot: 33}
	for _, width := range []int{52, 53, 120} {
		for _, height := range []int{12, 14, 16} {
			f := &fakeTTY{width: width, height: height, keys: []string{"\x1b[H", "\x1b[B", "\x1b[B", "\x1b[B", "\x1b[B", "\r"}}
			got, err := Choose(f, v)
			images := strings.Split(f.output.String(), "\x1b[H\x1b[2J")[1:]
			if err != nil || got != want || len(images) != 6 || !strings.Contains(images[0], colored(33)) ||
				!strings.Contains(images[0], colored(32)) || !strings.Contains(images[5], "["+colored(33)+"]") ||
				!strings.Contains(images[5], "More: ↓") || strings.Contains(images[5], colored(math.MaxInt)) {
				t.Fatalf("%dx%d: got %+v, %v; frames %q", width, height, got, err, images)
			}
		}
	}
	f := &fakeTTY{width: 53, height: 14, keys: []string{"\x1b[F", "shorter", "\r", "n"}}
	got, err := Choose(f, v)
	frames := strings.Split(f.output.String(), "\x1b[H\x1b[2J")[1:]
	if err != nil || got.Action != 0 || len(frames) != 4 ||
		!strings.Contains(frames[1], "["+colored(math.MaxInt)+"]") || !strings.Contains(frames[2], "["+colored(math.MaxInt)+"]") ||
		!strings.Contains(frames[2], "More: ↑") || !strings.Contains(frames[3], "Requested: "+describe(math.MaxInt)) {
		t.Fatalf("resize changed or lost focus: %+v, %v; frames %q", got, err, frames)
	}
}

func TestNumericIdentityAtMinimumSize(t *testing.T) {
	const id = "652c4414-78ba-46e6-9aa4-a295719d3721"
	v := fixture()
	big := v.Snapshot.Workspaces["big"]
	delete(v.Snapshot.Workspaces, "big")
	v.Snapshot.Workspaces[id] = big
	for _, target := range []string{"target", id} {
		v.Target = target
		f := &fakeTTY{width: 52, height: 12, keys: []string{"\x1b[F", "\x1b"}}
		got, err := Choose(f, v)
		if err != nil || got.Action != 0 || !strings.Contains(f.output.String(), id) || !strings.Contains(f.output.String(), "["+colored(math.MaxInt)+"]") {
			t.Fatalf("identity or number lost: %+v, %v; %q", got, err, f.output.String())
		}
	}
	v.Target = "target"
	delete(v.Snapshot.Workspaces, id)
	v.Snapshot.Workspaces[strings.Repeat("a", 10000)] = big
	f := &fakeTTY{width: 52, height: 12, keys: []string{"\x1b[F", "\r", "y"}}
	got, err := Choose(f, v)
	if err == nil || got.Action != 0 || f.restored != 1 || len(f.keys) != 2 || strings.Contains(f.output.String(), strings.Repeat("a", 100)) {
		t.Fatalf("unrenderable owner did not fail before confirmation: %+v, %v", got, err)
	}
}

func TestOpensOnSparseCurrent(t *testing.T) {
	v := fixture()
	v.Target = "big"
	f := &fakeTTY{width: 52, height: 12, keys: []string{"\r"}}
	got, err := Choose(f, v)
	if want := (badges.Change{Action: badges.Pin, Target: "big", Slot: math.MaxInt}); err != nil || got != want ||
		!strings.Contains(f.output.String(), "["+colored(math.MaxInt)+"]") ||
		!strings.Contains(f.output.String(), describe(math.MaxInt)+" · Current") {
		t.Fatalf("got %+v (%v): %q", got, err, f.output.String())
	}
}

func TestGridMovement(t *testing.T) {
	for _, tc := range []struct {
		key                 string
		from, action, to, a int
	}{
		{"D", 8, -1, 8, -1}, {"C", 7, -1, 7, -1},
		{"A", 5, -1, 5, -1}, {"B", 5, -1, 13, -1},
		{"B", 24, -1, 32, -1}, {"B", 25, -1, 32, -1}, {"B", 26, -1, 32, -1}, {"B", 27, -1, 32, -1},
		{"B", 28, -1, 33, -1}, {"B", 29, -1, 33, -1}, {"B", 30, -1, 33, -1}, {"B", 31, -1, 33, -1},
		{"A", 32, -1, 24, -1}, {"A", 33, -1, 28, -1},
		{"B", 44, -1, 44, 0}, {"B", 44, 0, 44, 1},
		{"A", 44, 1, 44, 0}, {"A", 44, 0, 44, -1},
		{"6~", 27, 0, 32, -1}, {"6~", 37, -1, 43, -1},
		{"5~", 41, -1, 35, -1}, {"5~", 33, -1, 0, -1},
		{"B", 39, -1, 41, -1}, {"B", 43, -1, 44, -1},
		{"C", 31, -1, 31, -1}, {"D", 32, -1, 32, -1},
		{"C", 39, -1, 39, -1}, {"D", 40, -1, 40, -1},
		{"C", 44, -1, 44, -1}, {"H", 44, -1, 0, -1}, {"F", 0, -1, 44, -1},
	} {
		if cursor, action := (gridLayout{count: 45, actions: 2, visible: 3}).move("\x1b["+tc.key, tc.from, tc.action); cursor != tc.to || action != tc.a {
			t.Errorf("%+v: got (%d,%d)", tc, cursor, action)
		}
	}
}

func TestArrowReachability(t *testing.T) {
	v := fixture()
	for i := range 11 {
		v.Snapshot.Workspaces[strconv.Itoa(i)] = badges.Workspace{State: badges.AssignedRoot,
			Assignment: badges.Assignment{Slot: 40 + i*11, Mode: badges.Auto}}
	}
	m, err := makeMenu(v)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.rows) != 45 || m.rows[44].change.Slot != math.MaxInt {
		t.Fatal("expected multiple sparse pages and a partial row ending at MaxInt")
	}
	type focus struct{ cursor, action int }
	for start := range m.rows {
		queue := []focus{{start, -1}}
		seen := map[focus]bool{queue[0]: true}
		for len(queue) > 0 {
			at := queue[0]
			queue = queue[1:]
			for _, key := range []string{"\x1b[A", "\x1b[B", "\x1b[C", "\x1b[D"} {
				c, a := m.layout(52, 12).move(key, at.cursor, at.action)
				if c < 0 || c >= len(m.rows) || a < -1 || a >= len(m.actions) {
					t.Fatalf("phantom position: %d, %d", c, a)
				}
				if next := (focus{c, a}); !seen[next] {
					seen[next] = true
					queue = append(queue, next)
				}
			}
		}
		for i := range m.rows {
			if !seen[focus{i, -1}] {
				t.Fatalf("from slot %d cannot reach %d by arrows", m.rows[start].change.Slot, m.rows[i].change.Slot)
			}
		}
	}
}

func TestActionHelpAtMinimumSize(t *testing.T) {
	v := fixture()
	v.Target = "other"
	f := &fakeTTY{width: 52, height: 12, keys: []string{"\x1b[F", "\x1b[B", "\r", "\x1b[B", "\r", "\x1b"}}
	if got, err := Choose(f, v); err != nil || got != (badges.Change{}) || f.restored != 1 || len(f.keys) != 0 {
		t.Fatalf("got %+v (%v): %q", got, err, f.output.String())
	}
	for _, text := range []string{"  > [ Unpin current badge ] (disabled)", "Already automatic; nothing to unpin",
		"  > [ Reset session badges… ]", "Reassign all; remove all pins", "Reset all badges in this session?",
		"Roots: 4 / Pins: 2", "All pins in this session will be removed.", "Type RESET, then Enter. Esc cancels."} {
		if !strings.Contains(f.output.String(), text) {
			t.Errorf("missing %q", text)
		}
	}
	for _, image := range strings.Split(f.output.String(), "\x1b[H\x1b[2J")[1:] {
		if lines := strings.Split(image, "\r\n"); len(lines) > 12 {
			t.Fatalf("too many rows: %q", lines)
		}
	}
}

func TestSwapGroupsAtMinimumSize(t *testing.T) {
	v := fixture()
	owner := strings.Repeat("B", 51)
	v.Snapshot.Workspaces[owner] = v.Snapshot.Workspaces["other"]
	delete(v.Snapshot.Workspaces, "other")
	v.Labels = map[string]string{owner: "unsafe\x1b[2J"}
	f := &fakeTTY{width: 52, height: 12, keys: []string{"\x1b[H", "\x1b[C", "\r", "n"}}
	if got, err := Choose(f, v); err != nil || got != (badges.Change{}) || f.restored != 1 {
		t.Fatalf("got %+v (%v): %q", got, err, f.output.String())
	}
	frames := strings.Split(f.output.String(), "\x1b[H\x1b[2J")
	for _, image := range frames[1:] {
		if len(strings.Split(image, "\r\n")) > 12 {
			t.Fatalf("wrong row budget: %q", image)
		}
	}
	want := strings.Join([]string{"Shared tab: other viewers can also confirm", "Swap with another automatic assignment?", owner, "",
		"Current: " + colored(6) + " Pinned", "Requested: Green square", "You get the requested badge (Pinned).",
		"Other gets your current badge (Auto).", "", "y confirms; n, Enter or Esc cancels."}, "\r\n")
	if !strings.HasSuffix(frames[len(frames)-1], want) || strings.Contains(f.output.String(), "unsafe") {
		t.Fatalf("bad prompt or unsafe owner: %q", frames[len(frames)-1])
	}
}

func TestResetLargeCounts(t *testing.T) {
	v := fixture()
	for i := range 1000 {
		v.Snapshot.Workspaces[strconv.Itoa(i)] = badges.Workspace{State: badges.AssignedRoot,
			Assignment: badges.Assignment{Slot: i + 100, Mode: badges.Pinned}}
	}
	v.Snapshot.Workspaces["linked"] = badges.Workspace{State: badges.NonRoot}
	v.Snapshot.Workspaces["new"] = badges.Workspace{State: badges.NewRoot}
	f := &fakeTTY{width: 52, height: 12, keys: []string{"\x1b[F", "\x1b[B", "\x1b[B", "\r", "R", "x"}}
	if got, err := Choose(f, v); err != nil || got != (badges.Change{}) || f.restored != 1 {
		t.Fatalf("got %+v (%v)", got, err)
	}
	want := "Reset all badges in this session?\r\nRoots: 1005 / Pins: 1002\r\n\r\nAll pins in this session will be removed.\r\n\r\nType RESET, then Enter. Esc cancels.\r\n> R"
	if !strings.HasSuffix(f.output.String(), want) {
		t.Fatal("missing grouped Reset prompt with initial counts")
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
	if k == "shorter" {
		f.height = 12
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
		{"pin current", []string{"\r", "\r"}, badges.Change{Action: badges.Pin, Target: "target", Slot: 6}, 1},
		{"free", []string{"\x1b[6~", "\r"}, badges.Change{Action: badges.Pin, Target: "target", Slot: 33}, 0},
		{"swap", []string{"\x1b[H", "\x1b[C", "\r", "resize", "y", "y"}, badges.Change{Action: badges.Swap, Target: "target", Slot: 2, Confirmed: true}, 1},
		{"swap defaults to cancel", []string{"\x1b[H", "\x1b[C", "\r", "\r", "y"}, badges.Change{}, 1},
		{"other pin unavailable", []string{"\x1b[H", "\x1b[C", "\x1b[C", "\r", "\x1b"}, badges.Change{}, 0},
		{"unpin", []string{"\x1b[F", "\x1b[B", "\r"}, badges.Change{Action: badges.Unpin, Target: "target"}, 0},
		{"reset", []string{"\x1b[F", "\x1b[B", "\x1b[B", "\r", "R", "E", "S", "E", "T", "\r", "\r"}, badges.Change{Action: badges.Reset, Confirmed: true}, 1},
		{"reset incomplete", []string{"\x1b[F", "\x1b[B", "\x1b[B", "\r", "R", "\r"}, badges.Change{}, 0},
		{"reset paste refused", []string{"\x1b[F", "\x1b[B", "\x1b[B", "\r", "RESET\r"}, badges.Change{}, 0},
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
			if !strings.Contains(f.output.String(), "Shared tab: other viewers can also confirm") || strings.Contains(f.output.String(), "opaque") {
				t.Fatal("warning missing or opaque session leaked")
			}
			if got.Action == badges.Unpin && !strings.Contains(f.output.String(), "Keep badge; return to automatic\r\n  > [ Unpin current badge ]") {
				t.Fatal("missing enabled Unpin focus and help")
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
	f := &fakeTTY{width: 80, height: 15, keys: []string{"\x1b[F", "\x1b[B", "\x1b[B", "\r", "R"}}
	if got, err := Choose(f, fixture()); err != nil || got.Action != 0 || f.restored != 1 {
		t.Fatalf("EOF: got %+v, %v", got, err)
	}
}
