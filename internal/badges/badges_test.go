package badges

import (
	"maps"
	"math"
	"strconv"
	"testing"
)

func snapshot(ws map[string]Workspace) Snapshot { return Snapshot{"server A", true, ws} }
func assigned(slot int, mode Mode) Workspace    { return Workspace{AssignedRoot, Assignment{slot, mode}} }

func check(t *testing.T, expected, current Snapshot, change Change, want map[string]Assignment) {
	t.Helper()
	before := maps.Clone(current.Workspaces)
	old := maps.Clone(expected.Workspaces)
	got, err := ApplyWithChoice(expected, current, change, nil)
	if want == nil {
		if err == nil || got != nil {
			t.Fatalf("wanted refusal, got %v, %v", got, err)
		}
	} else if err != nil || !maps.Equal(got, want) || got == nil {
		t.Fatalf("got %v, %v; want %v", got, err, want)
	}
	if !maps.Equal(before, current.Workspaces) || !maps.Equal(old, expected.Workspaces) {
		t.Fatal("mutated inputs")
	}
}

func TestReconcile(t *testing.T) {
	action := Change{Action: Reconcile}
	for _, order := range [][]string{{"w2", "w10"}, {"w10", "w2"}} {
		s := snapshot(map[string]Workspace{
			"keep": assigned(2, Pinned), "live": assigned(5, Auto),
			"closed": {Retired, Assignment{1, Auto}}, "demoted": {Retired, Assignment{3, Pinned}},
			"child": {State: NonRoot},
		})
		for _, id := range order {
			s.Workspaces[id] = Workspace{State: NewRoot}
		}
		want := map[string]Assignment{"w10": {9, Auto}, "keep": {2, Pinned}, "w2": {19, Auto}, "live": {5, Auto}}
		check(t, s, s, action, want)
		for id, a := range want {
			s.Workspaces[id] = Workspace{AssignedRoot, a}
		}
		delete(s.Workspaces, "closed")
		s.Workspaces["demoted"] = Workspace{State: NonRoot}
		check(t, s, s, action, want)
	}
}

func TestInvalidSnapshots(t *testing.T) {
	for _, tc := range []struct {
		name string
		ws   Workspace
	}{
		{"duplicate", assigned(1, Auto)}, {"lost", Workspace{State: AssignedRoot}},
		{"retired conflicts with live", Workspace{Retired, Assignment{1, Auto}}},
		{"unknown role or conflict", Workspace{}}, {"negative", assigned(-1, Auto)},
		{"unknown mode", assigned(2, Mode(99))}, {"metadata on child", Workspace{NonRoot, Assignment{2, Pinned}}},
		{"metadata on new root", Workspace{NewRoot, Assignment{2, Pinned}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := snapshot(map[string]Workspace{"a": assigned(1, Pinned), "b": tc.ws})
			for _, a := range []Change{{Action: Reconcile}, {Action: Reset, Confirmed: true}, {Action: Pin, Target: "a", Slot: 3}} {
				check(t, s, s, a, nil)
			}
		})
	}
	s := snapshot(map[string]Workspace{"a": {Retired, Assignment{1, Pinned}}, "b": {State: NewRoot}})
	bad := s
	bad.Complete = false
	check(t, s, bad, Change{Action: Reconcile}, nil)
	check(t, bad, s, Change{Action: Reconcile}, nil)
	bad = s
	bad.Session = ""
	check(t, bad, bad, Change{Action: Reconcile}, nil)
}

func TestActions(t *testing.T) {
	s := snapshot(map[string]Workspace{"a": assigned(4, Pinned), "b": assigned(2, Auto), "c": assigned(3, Pinned)})
	for _, tc := range []struct {
		name   string
		change Change
		want   map[string]Assignment
	}{
		{"pin current", Change{Pin, "b", 2, false}, map[string]Assignment{"a": {4, Pinned}, "b": {2, Pinned}, "c": {3, Pinned}}},
		{"pin free", Change{Pin, "b", 1, false}, map[string]Assignment{"a": {4, Pinned}, "b": {1, Pinned}, "c": {3, Pinned}}},
		{"unpin", Change{Unpin, "a", 0, false}, map[string]Assignment{"a": {4, Auto}, "b": {2, Auto}, "c": {3, Pinned}}},
		{"swap", Change{Swap, "a", 2, true}, map[string]Assignment{"a": {2, Pinned}, "b": {4, Auto}, "c": {3, Pinned}}},
		{"swap unconfirmed", Change{Swap, "a", 2, false}, nil},
		{"swap foreign pin", Change{Swap, "a", 3, true}, nil},
		{"swap free", Change{Swap, "a", 1, true}, nil},
		{"pin occupied auto", Change{Pin, "a", 2, true}, nil},
		{"pin occupied pinned", Change{Pin, "a", 3, true}, nil},
		{"pin zero", Change{Pin, "a", 0, false}, nil},
		{"missing target", Change{Unpin, "missing", 0, false}, nil},
		{"reset", Change{Action: Reset, Confirmed: true}, map[string]Assignment{"a": {1, Auto}, "b": {10, Auto}, "c": {19, Auto}}},
		{"reset unconfirmed", Change{Action: Reset}, nil},
		{"reset with slot", Change{Action: Reset, Slot: 1, Confirmed: true}, nil},
		{"reconcile with target", Change{Action: Reconcile, Target: "a"}, nil},
		{"unknown action", Change{}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) { check(t, s, s, tc.change, tc.want) })
	}
}

func TestSessionsAndStaleDecision(t *testing.T) {
	a := snapshot(map[string]Workspace{"w1": assigned(2, Pinned), "w2": assigned(1, Auto)})
	otherSession := a
	otherSession.Session = "server B"
	action := Change{Swap, "w1", 1, true}
	check(t, a, otherSession, action, nil) // Identical assignments do not prove session identity.
	b := Snapshot{"server B", true, map[string]Workspace{"w1": assigned(7, Auto), "w2": assigned(3, Pinned)}}
	check(t, a, a, action, map[string]Assignment{"w1": {1, Pinned}, "w2": {2, Auto}})
	check(t, b, b, Change{Action: Reconcile}, map[string]Assignment{"w1": {7, Auto}, "w2": {3, Pinned}})
	check(t, b, b, Change{Pin, "w1", 9, false}, map[string]Assignment{"w1": {9, Pinned}, "w2": {3, Pinned}})
	check(t, a, a, Change{Action: Reconcile}, map[string]Assignment{"w1": {2, Pinned}, "w2": {1, Auto}})
	for _, replacement := range []Workspace{assigned(1, Pinned), assigned(3, Auto), {Retired, Assignment{1, Auto}}} {
		next := snapshot(maps.Clone(a.Workspaces))
		next.Workspaces["w2"] = replacement
		check(t, a, next, action, nil)
	}
	fresh := Snapshot{"new incarnation", true, map[string]Workspace{"w1": {State: NewRoot}, "w2": {State: NewRoot}}}
	check(t, a, fresh, action, nil)
	check(t, fresh, fresh, Change{Action: Reconcile}, map[string]Assignment{"w1": {1, Auto}, "w2": {10, Auto}})
}

func TestBalancedChoiceAndNumericFallback(t *testing.T) {
	for _, last := range []bool{false, true} {
		used := make(map[int]string)
		var colors [8]int
		var shapes [4]int
		for i := 0; i < 32; i++ {
			slot := graphical(used, func(n int) int {
				if last {
					return n - 1
				}
				return 0
			})
			if slot < 1 || slot > 32 || used[slot] != "" {
				t.Fatalf("invalid choice %d after %d allocations", slot, i)
			}
			used[slot] = strconv.Itoa(slot)
			colors[(slot-1)%8]++
			shapes[(slot-1)/8]++
			if i == 7 && (colors != [8]int{1, 1, 1, 1, 1, 1, 1, 1} || shapes != [4]int{2, 2, 2, 2}) {
				t.Fatalf("colors %v shapes %v", colors, shapes)
			}
		}
		ws := map[string]Workspace{"new": {State: NewRoot}, "numeric-pin": assigned(33, Pinned)}
		for slot, id := range used {
			ws[id] = assigned(slot, Auto)
		}
		s := snapshot(ws)
		got, err := ApplyWithChoice(s, s, Change{Action: Reconcile}, func(int) int {
			t.Fatal("numeric allocation must not draw")
			return 0
		})
		if err != nil || got["new"] != (Assignment{34, Auto}) || got["numeric-pin"] != (Assignment{33, Pinned}) {
			t.Fatalf("assignments %v, error %v", got, err)
		}
		delete(ws, "numeric-pin")
		got, err = ApplyWithChoice(s, s, Change{Action: Reconcile}, nil)
		if err != nil || got["new"] != (Assignment{33, Auto}) {
			t.Fatalf("first free numeric assignment: %v, error %v", got, err)
		}
	}
}

func TestGraphicalTieSetWithNumericPin(t *testing.T) {
	s := snapshot(map[string]Workspace{"pin": assigned(33, Pinned), "new": {State: NewRoot}})
	for index := range 28 {
		got, err := ApplyWithChoice(s, s, Change{Action: Reconcile}, func(n int) int {
			if n != 28 {
				t.Fatalf("got %d candidates, want 28", n)
			}
			return index
		})
		want := 8*(index/7) + index%7 + 2
		if err != nil || got["new"] != (Assignment{want, Auto}) {
			t.Fatalf("candidate %d: %v, %v; want %d", index, got, err, want)
		}
	}
}

func TestSequentialHolesAndNumericPins(t *testing.T) {
	for _, full := range []bool{false, true} {
		ws := map[string]Workspace{"new": {State: NewRoot}, "pin": assigned(34, Pinned), "one": assigned(1, Auto)}
		want := 2
		if full {
			for i := 2; i <= 32; i++ {
				ws[strconv.Itoa(i)] = assigned(i, Auto)
			}
			want = 33
		} else {
			ws["three"] = assigned(3, Auto)
		}
		s := snapshot(ws)
		got, err := ApplyWithPolicy(s, s, Change{Action: Reconcile}, func(int) int { t.Fatal("sequential drew randomness"); return 0 }, true)
		if err != nil || got["new"] != (Assignment{want, Auto}) || got["pin"] != (Assignment{34, Pinned}) {
			t.Fatalf("got %v, %v", got, err)
		}
	}
}

func TestMarker(t *testing.T) {
	keys := []string{"wsb_01", "wsb_02", "wsb_03", "wsb_04", "wsb_05", "wsb_06", "wsb_07", "wsb_08"}
	values := []string{"■", "▲", "◆", "▮"}
	for i := 1; i <= 48; i++ {
		want := strconv.Itoa(i)
		if i <= 32 {
			want = values[(i-1)/8]
		}
		key, value, err := Marker(i)
		if err != nil || key != keys[(i-1)%8] || value != want {
			t.Fatalf("slot %d: %s=%s, %v", i, key, value, err)
		}
	}
	if k, v, e := Marker(math.MaxInt); e != nil || k != "wsb_07" || v != strconv.Itoa(math.MaxInt) {
		t.Fatalf("max slot: %s=%s, %v", k, v, e)
	}
	for _, i := range []int{math.MinInt, -1, 0} {
		if _, _, e := Marker(i); e == nil {
			t.Fatalf("accepted %d", i)
		}
	}
}
