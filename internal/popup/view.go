// Package popup previews badge choices and returns an intent. It does not
// identify the session, apply assignments or publish metadata.
package popup

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/roman-kozin/herdr-workspace-badges/internal/badges"
)

// View describes one fixed target and the snapshot shown to the user. Session
// is a display label; Snapshot.Session is opaque and is never displayed.
type View struct {
	Target, Session string
	Snapshot        badges.Snapshot
}

type row struct {
	text   string
	change badges.Change
}

type menu struct {
	header      []string
	rows        []row
	roots, pins int
}

func makeMenu(v View) (menu, error) {
	var m menu
	if len(v.Snapshot.Workspaces) > 4096 || v.Target == "" || v.Session == "" {
		return m, errors.New("missing target or session, or too many workspaces")
	}
	target, ok := v.Snapshot.Workspaces[v.Target]
	if !ok || (target.State != badges.AssignedRoot && target.State != badges.NewRoot) {
		return m, errors.New("target is not a live root")
	}
	if _, err := badges.Apply(v.Snapshot, v.Snapshot, badges.Change{Action: badges.Reconcile}); err != nil {
		return m, errors.New("invalid badge snapshot")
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
		if slot > 32 {
			extra = append(extra, slot)
		}
	}
	for slot := 33; ; slot++ {
		if owners[slot] == "" {
			extra = append(extra, slot)
			break
		}
		if slot == math.MaxInt {
			break
		}
	}
	slices.Sort(extra)
	current := "none"
	if target.State == badges.AssignedRoot {
		current = slotText(target.Assignment.Slot) + " / " + mode(target.Assignment.Mode)
	}
	m.header = []string{"Change Badge", "Target: " + safe(v.Target), "Current: " + current,
		"Shared tab: keystrokes can mix. Any viewer of", "this tab can confirm changes, including Reset."}
	add := func(slot int) {
		label := slotText(slot)
		change := badges.Change{Target: v.Target, Slot: slot}
		owner := owners[slot]
		switch {
		case owner == "":
			change.Action = badges.Pin
			label += " / free"
		case owner == v.Target:
			change.Action = badges.Pin
			label += " / current " + mode(target.Assignment.Mode) + " " + safe(owner)
		case v.Snapshot.Workspaces[owner].Assignment.Mode == badges.Pinned:
			label += " / pinned (unavailable) " + safe(owner)
		default:
			change.Action = badges.Swap
			label += " / auto (swap) " + safe(owner)
		}
		if pending {
			change.Action = 0
		}
		m.rows = append(m.rows, row{label, change})
	}
	for slot := 1; slot <= 32; slot++ {
		add(slot)
	}
	for _, slot := range extra {
		add(slot)
	}
	if !pending && target.Assignment.Mode == badges.Pinned {
		m.rows = append(m.rows, row{"Unpin (keep current slot)", badges.Change{Action: badges.Unpin, Target: v.Target}})
	}
	m.rows = append(m.rows, row{"Reset session...", badges.Change{Action: badges.Reset}}, row{text: "Cancel"})
	return m, nil
}

func slotText(slot int) string {
	key, mark, _ := badges.Marker(slot)
	colors := [...]string{"Blue", "Green", "Orange", "Purple", "Yellow", "Pink", "Cyan", "Red"}
	text := colors[key[len(key)-1]-'1'] + " " + mark
	if slot <= 32 {
		text += " #" + strconv.Itoa(slot)
	}
	return text
}

func mode(m badges.Mode) string {
	if m == badges.Pinned {
		return "pinned"
	}
	return "auto"
}

func safe(s string) string {
	const limit = 40
	if len(s) > limit {
		end := 0
		for i := range s {
			if i > limit {
				break
			}
			end = i
		}
		return strconv.QuoteToASCII(s[:end]) + "..."
	}
	return strconv.QuoteToASCII(s)
}

func frame(width int, lines []string) string {
	var b strings.Builder
	b.WriteString("\x1b[H\x1b[2J")
	for i, line := range lines {
		if i != 0 {
			b.WriteString("\r\n")
		}
		remaining := width - 1 // Avoid the terminal's automatic wrap column.
		for _, r := range line {
			cost := 1
			if r > 127 {
				cost = 2
			}
			remaining -= cost
			if remaining < 0 {
				break
			}
			b.WriteRune(r)
		}
	}
	return b.String()
}

func (m menu) resetPrompt(session string) []string {
	return []string{"Reset session: " + safe(session), fmt.Sprintf("Roots: %d / Pins: %d", m.roots, m.pins),
		"All pins in this session will be removed.", "Type RESET, then Enter. Esc cancels."}
}
