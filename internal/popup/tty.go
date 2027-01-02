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
func Choose(t Terminal, v View, resetMode ...func() (string, error)) (choice badges.Change, err error) {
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
	cursor, action, top := m.cursor, -1, 0
	var pending badges.Change
	var typed, allocation string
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
		header := m.name(m.target, cols-1-cells(separator+m.current)) + separator + m.current
		lines := []string{header, "Shared tab: other viewers can also confirm"}
		if cells(header) >= cols {
			lines = []string{m.name(m.target, cols-1), m.current + " | Others can confirm"}
		}
		layout := m.layout(cols, height)
		top = layout.scroll(top, cursor)
		switch pending.Action {
		case badges.Swap:
			lines = append(lines, m.swapPrompt(cursor, cols)...)
		case badges.Reset:
			lines = append(lines, m.resetPrompt()...)
			if allocation != "" {
				lines = append(lines, "Allocation: "+allocation)
			}
			lines = append(lines, "> "+typed)
		default:
			lines = append(lines, m.grid(layout, cursor, action, top)...)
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
				cursor, action = layout.move(key, cursor, action)
				continue
			}
			selected := m.rows[cursor].change
			if action >= 0 {
				selected = m.actions[action].change
			}
			switch selected.Action {
			case badges.Swap, badges.Reset:
				if selected.Action == badges.Reset && len(resetMode) != 0 {
					allocation, err = resetMode[0]()
					if err != nil {
						return choice, err
					}
				}
				pending = selected
			case badges.Pin, badges.Unpin:
				return selected, nil
			}
		}
	}
}
