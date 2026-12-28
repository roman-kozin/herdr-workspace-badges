package popup

import (
	"errors"
	"io"
	"strings"

	"github.com/roman-kozin/herdr-workspace-badges/internal/badges"
)

// Terminal is the offline TTY boundary. Enter must reject non-TTY input or
// output; if it changes terminal state it must return a restore function even
// on failure. ReadKey returns exactly one key (including its escape sequence),
// or the empty string for a resize. The adapter owns byte framing and must not
// split paste or malformed escape sequences into actionable keys.
type Terminal interface {
	Enter() (restore func() error, err error)
	Size() (cols, rows int, err error)
	ReadKey() (string, error)
	io.Writer
}

// Choose returns one intent, or a zero Change on cancellation or error.
// A restore failure invalidates even a confirmed choice.
func Choose(t Terminal, v View) (choice badges.Change, err error) {
	m, err := makeMenu(v)
	if err != nil {
		return choice, err
	}
	restore, err := t.Enter()
	if restore != nil {
		defer func() {
			if e := restore(); e != nil {
				choice = badges.Change{}
				err = errors.Join(err, e)
			}
		}()
	}
	if err != nil {
		return choice, err
	}
	if restore == nil {
		return choice, errors.New("terminal restoration unavailable")
	}
	cursor, action := m.cursor, -1
	var pending badges.Change
	var typed string
	for {
		cols, height, err := t.Size()
		if err != nil {
			return choice, err
		}
		if cols < 52 || height < 12 {
			return choice, errors.New("terminal too small for Change Badge")
		}
		cols, height = min(cols, 120), min(height, 64)
		const separator = " · "
		lines := []string{m.name(m.target, cols-1-cells(separator+m.current)) + separator + m.current,
			"Shared tab: other viewers can also confirm"}
		switch pending.Action {
		case badges.Swap:
			r := m.rows[cursor]
			other := "Swap with "
			lines = append(lines, "Swap with another automatic assignment?",
				other+m.name(r.owner, cols-1-cells(other)), describe(r.change.Slot)+" · Swap",
				"Your old slot goes to the other owner.", "Press y to confirm; Enter or Esc cancels.")
		case badges.Reset:
			lines = append(lines, m.resetPrompt()...)
			lines = append(lines, "> "+typed)
		default:
			lines = append(lines, m.grid(cursor, action, cols)...)
		}
		image, err := frame(cols, height, lines)
		if err != nil {
			return choice, err
		}
		if n, err := io.WriteString(t, image); err != nil {
			return choice, err
		} else if n != len(image) {
			return choice, io.ErrShortWrite
		}
		key, err := t.ReadKey()
		if errors.Is(err, io.EOF) {
			return choice, nil
		}
		if err != nil {
			return choice, err
		}
		if key == "\x1b" {
			return choice, nil
		}
		if key == "" {
			continue
		}
		enter := key == "\r" || key == "\n"
		switch pending.Action {
		case badges.Swap:
			if key == "y" {
				pending.Confirmed = true
				return pending, nil
			}
			if enter || key == "n" {
				return choice, nil
			}
		case badges.Reset:
			if enter {
				if typed == "RESET" {
					pending.Confirmed = true
					return pending, nil
				}
				return choice, nil
			}
			if key == "\x7f" || key == "\b" {
				if len(typed) > 0 {
					typed = typed[:len(typed)-1]
				}
			} else if len(key) == 1 && len(typed) < len("RESET") && strings.HasPrefix("RESET", typed+key) {
				typed += key
			} else {
				return choice, nil
			}
		default:
			if !enter {
				cursor, action = move(key, cursor, action, len(m.rows), len(m.actions))
				continue
			}
			selected := m.rows[cursor].change
			if action >= 0 {
				selected = m.actions[action].change
			}
			switch selected.Action {
			case badges.Swap, badges.Reset:
				pending = selected
			case badges.Pin, badges.Unpin:
				return selected, nil
			}
		}
	}
}
