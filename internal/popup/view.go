// Package popup previews badge choices and returns an intent. It does not
// identify the session, apply assignments or publish metadata.
package popup

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/roman-kozin/herdr-workspace-badges/internal/badges"
)

// Labels are display-only and never participate in a Change.
type View struct {
	Target, Session string
	Snapshot        badges.Snapshot
	Labels          map[string]string
}

type row struct {
	status, owner string
	change        badges.Change
}

type menu struct {
	target, current string
	rows            []row
	actions         []menuAction
	cursor          int
	roots, pins     int
	names           map[string]string
}

type menuAction struct {
	label, detail string
	change        badges.Change
}

const (
	graphicCols = 8
	gridRows    = 4
	graphicEnd  = graphicCols * gridRows
	numericCols = 2
)

func makeMenu(v View) (menu, error) {
	var m menu
	if len(v.Snapshot.Workspaces) > 4096 || v.Target == "" || v.Session == "" {
		return m, errors.New("missing target or session, or too many workspaces")
	}
	target, ok := v.Snapshot.Workspaces[v.Target]
	if !ok || (target.State != badges.AssignedRoot && target.State != badges.NewRoot) {
		return m, errors.New("target is not a live root")
	}
	if _, err := badges.ApplyWithChoice(v.Snapshot, v.Snapshot, badges.Change{Action: badges.Reconcile}, nil); err != nil {
		return m, errors.New("invalid badge snapshot")
	}
	m.names = displayNames(v)
	m.target = v.Target
	m.current = "Unassigned"
	if target.State == badges.AssignedRoot {
		m.current = colored(target.Assignment.Slot) + " " + mode(target.Assignment.Mode)
	}
	owners := make(map[int]string)
	var extra []int
	pending := false
	for id, ws := range v.Snapshot.Workspaces {
		if ws.State == badges.NewRoot {
			m.roots++
			pending = true
		}
		if ws.State != badges.AssignedRoot {
			continue
		}
		m.roots++
		if ws.Assignment.Mode == badges.Pinned {
			m.pins++
		}
		slot := ws.Assignment.Slot
		owners[slot] = id
		if slot > graphicEnd {
			extra = append(extra, slot)
		}
	}
	// A missing slot occurs after at most len(owners) consecutive occupied slots.
	for slot := graphicEnd + 1; ; slot++ {
		if owners[slot] == "" {
			extra = append(extra, slot)
			break
		}
	}
	slices.Sort(extra)
	add := func(slot int) {
		r := row{owner: owners[slot], change: badges.Change{Target: v.Target, Slot: slot}}
		switch {
		case r.owner == "":
			r.change.Action, r.status = badges.Pin, "Available"
		case r.owner == v.Target:
			m.cursor = len(m.rows)
			r.change.Action, r.status, r.owner = badges.Pin, "Current", ""
		case v.Snapshot.Workspaces[r.owner].Assignment.Mode == badges.Pinned:
			r.status = "Pinned by"
		default:
			r.change.Action, r.status = badges.Swap, "Swap with"
		}
		if pending {
			r.change.Action = 0
		}
		m.rows = append(m.rows, r)
	}
	for slot := 1; slot <= graphicEnd; slot++ {
		add(slot)
	}
	for _, slot := range extra {
		add(slot)
	}
	unpin := menuAction{label: "Unpin current badge", detail: "Already automatic; nothing to unpin"}
	if pending {
		unpin.detail = "Unpin unavailable until badges are assigned"
	} else if target.Assignment.Mode == badges.Pinned {
		unpin.detail = "Keep badge; return to automatic"
		unpin.change = badges.Change{Action: badges.Unpin, Target: v.Target}
	}
	m.actions = []menuAction{unpin, {label: "Reset session badges…", detail: "Reassign all; remove all pins", change: badges.Change{Action: badges.Reset}}}
	return m, nil
}

// This is the default Setup palette, independent of custom sidebar styling.
var colors = [...]struct {
	name string
	rgb  uint32
}{
	{"Blue", 0x4D9FFF}, {"Green", 0x43D17A}, {"Orange", 0xFF8C32}, {"Purple", 0xAE7AFF},
	{"Yellow", 0xFFD43B}, {"Pink", 0xFF62C0}, {"Cyan", 0x20D9E5}, {"Red", 0xFF5252},
}

func colored(slot int) string {
	_, glyph, _ := badges.Marker(slot)
	rgb := colors[(slot-1)%8].rgb
	return fmt.Sprintf("\x1b[38;2;%d;%d;%dm%s\x1b[0m", rgb>>16, rgb>>8&255, rgb&255, glyph)
}

func describe(slot int) string {
	name := colors[(slot-1)%8].name
	if slot > graphicEnd {
		return fmt.Sprintf("%s %d", name, slot)
	}
	return name + " " + [...]string{"square", "triangle", "diamond", "bar"}[(slot-1)/8]
}

func mode(m badges.Mode) string {
	if m == badges.Pinned {
		return "Pinned"
	}
	return "Auto"
}

func safeLabel(s string) string {
	if !utf8.ValidString(s) {
		return ""
	}
	for _, r := range s {
		if r == utf8.RuneError || !unicode.IsPrint(r) || unicode.Is(unicode.Cf, r) || unicode.IsMark(r) {
			return ""
		}
	}
	return strings.TrimSpace(s)
}

func displayNames(v View) map[string]string {
	names, counts := make(map[string]string), make(map[string]int)
	for id := range v.Snapshot.Workspaces {
		if label := safeLabel(v.Labels[id]); label != "" {
			names[id] = label
			counts[foldLabel(label)]++
		}
		if !strings.EqualFold(id, names[id]) {
			counts[foldLabel(id)]++
		}
	}
	for id, name := range names {
		if counts[foldLabel(name)] != 1 {
			delete(names, id)
		}
	}
	return names
}

func foldLabel(s string) string {
	return strings.Map(func(r rune) rune {
		lowest := r
		for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
			lowest = min(lowest, next)
		}
		return lowest
	}, s)
}

func (m menu) name(id string, room int) string {
	if name := m.names[id]; name != "" && cells(name) <= room {
		return name
	}
	if name := safeLabel(id); name != "" && cells(name) <= room {
		return name
	}
	// Quote unusual IDs; the frame refuses to display a clipped identity.
	return fmt.Sprintf("%+q", id)
}

// Count non-ASCII conservatively as two cells. Only trusted SGR is zero-width.
func cells(s string) int {
	n := 0
	for len(s) > 0 {
		if rest, ok := strings.CutPrefix(s, "\x1b[0m"); ok {
			s = rest
			continue
		}
		if rgb, ok := strings.CutPrefix(s, "\x1b[38;2;"); ok {
			params, rest, found := strings.Cut(rgb, "m")
			if found && params != "" && strings.Trim(params, "0123456789;") == "" {
				s = rest
				continue
			}
		}
		r, width := utf8.DecodeRuneInString(s)
		s = s[width:]
		n++
		if r > 127 {
			n++
		}
	}
	return n
}

func frame(width, height int, lines []string) (string, error) {
	if len(lines) > height {
		return "", errors.New("Change Badge layout too tall")
	}
	for _, line := range lines {
		if cells(line) >= width {
			return "", errors.New("Change Badge text does not fit terminal")
		}
	}
	return "\x1b[H\x1b[2J" + strings.Join(lines, "\r\n"), nil
}

type gridLayout struct {
	count, actions, width, visible int
}

func (m menu) layout(width, height int) gridLayout {
	// Two header rows, the glyph grid, up to two detail rows, actions and footer.
	return gridLayout{len(m.rows), len(m.actions), width, height - 2 - gridRows - 2 - len(m.actions) - 1}
}

func (l gridLayout) numericRows() int { return (l.count - graphicEnd + numericCols - 1) / numericCols }

func (l gridLayout) scroll(top, cursor int) int {
	if cursor < graphicEnd {
		return 0
	}
	row := (cursor - graphicEnd) / numericCols
	return min(max(0, l.numericRows()-l.visible), max(row-l.visible+1, min(top, row)))
}

func (l gridLayout) move(key string, cursor, action int) (int, int) {
	cols, start := graphicCols, 0
	if cursor >= graphicEnd {
		cols, start = numericCols, graphicEnd
	}
	row := start + (cursor-start)/cols*cols
	end := l.count
	if start == 0 {
		end = graphicEnd
	}
	switch key {
	case "\x1b[A", "\x1bOA":
		if action >= 0 {
			return cursor, action - 1
		}
		if row > start {
			return cursor - cols, -1
		}
		if start == graphicEnd {
			return graphicEnd - graphicCols + (cursor-row)*graphicCols/numericCols, -1
		}
	case "\x1b[B", "\x1bOB":
		if action >= 0 || (start == graphicEnd && row+cols >= end) {
			return cursor, min(action+1, l.actions-1)
		}
		if start == 0 && row+cols == end {
			return min(graphicEnd+(cursor-row)*numericCols/graphicCols, l.count-1), -1
		}
		return min(cursor+cols, end-1), -1
	case "\x1b[C", "\x1bOC":
		if action < 0 {
			return min(cursor+1, row+cols-1, end-1), -1
		}
	case "\x1b[D", "\x1bOD":
		if action < 0 {
			return max(row, cursor-1), -1
		}
	case "\x1b[5~":
		if start == graphicEnd && cursor-graphicEnd >= l.visible*numericCols {
			return cursor - l.visible*numericCols, -1
		}
		return 0, -1
	case "\x1b[6~":
		if start == 0 {
			return graphicEnd, -1
		}
		return min(cursor+l.visible*numericCols, l.count-1), -1
	case "\x1b[H", "\x1bOH", "\x1b[1~", "\x1b[7~":
		return 0, -1
	case "\x1b[F", "\x1bOF", "\x1b[4~", "\x1b[8~":
		return l.count - 1, -1
	}
	return cursor, action
}

func (m menu) grid(l gridLayout, cursor, action, top int) []string {
	width := l.width
	var lines []string
	appendRows := func(start, end, cols, cellWidth int) {
		for first := start; first < end; first += cols {
			var line strings.Builder
			line.WriteString(strings.Repeat(" ", (width-cols*cellWidth)/2))
			for i := first; i < min(first+cols, end); i++ {
				mark := colored(m.rows[i].change.Slot)
				cell := " " + mark + " "
				if i == cursor && action < 0 {
					cell = "[" + mark + "]"
				}
				line.WriteString(cell)
				n := cells(cell)
				if i < graphicEnd {
					n = 3 // Two ASCII delimiters and one trusted marker in the usual terminal width.
				}
				line.WriteString(strings.Repeat(" ", cellWidth-n))
			}
			lines = append(lines, strings.TrimRight(line.String(), " "))
		}
	}
	appendRows(0, graphicEnd, graphicCols, 4)
	start := graphicEnd + top*numericCols
	end := min(l.count, start+l.visible*numericCols)
	appendRows(start, end, numericCols, 24) // Fits a full int and its delimiters.
	if action < 0 {
		r := m.rows[cursor]
		detail := describe(r.change.Slot) + " · " + r.status
		if r.owner != "" {
			room := width - cells(detail) - 2
			owner := m.name(r.owner, room)
			if cells(owner) > room {
				lines = append(lines, detail)
				detail = m.name(r.owner, width-1)
			} else {
				detail += " " + owner
			}
		}
		lines = append(lines, detail)
	}
	if action >= 0 {
		lines = append(lines, m.actions[action].detail)
	}
	for i, a := range m.actions {
		prefix := "    "
		if i == action {
			prefix = "  > "
		}
		label := prefix + "[ " + a.label + " ]"
		if a.change.Action == 0 {
			label += " (disabled)"
		}
		lines = append(lines, label)
	}
	if start > graphicEnd || end < l.count {
		more := ""
		if start > graphicEnd {
			more += "↑"
		}
		if end < l.count {
			more += "↓"
		}
		return append(lines, "↑↓←→ Move  Enter Select  Esc  More: "+more)
	}
	return append(lines, "↑↓←→ Move   Enter Select   Esc Close")
}

func (m menu) swapPrompt(cursor, width int) []string {
	r := m.rows[cursor]
	const ownerPrefix = "Other: "
	owner := ownerPrefix + m.name(r.owner, width-1-cells(ownerPrefix))
	if cells(owner) >= width {
		owner = m.name(r.owner, width-1)
	}
	return []string{"Swap with another automatic assignment?", owner, "",
		"Current: " + m.current, "Requested: " + describe(r.change.Slot),
		"You get the requested badge (Pinned).", "Other gets your current badge (Auto).", "",
		"y confirms; n, Enter or Esc cancels."}
}

func (m menu) resetPrompt() []string {
	return []string{"Reset all badges in this session?", fmt.Sprintf("Roots: %d / Pins: %d", m.roots, m.pins), "",
		"All pins in this session will be removed.", "", "Type RESET, then Enter. Esc cancels."}
}
