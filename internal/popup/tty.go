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
	cursor, top := 0, 0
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
		page := height - len(m.header) - 2
		lines := append([]string(nil), m.header...)
		switch pending.Action {
		case badges.Swap:
			lines = append(lines, "Swap with another automatic assignment?", m.rows[cursor].text,
				"Your old slot goes to the other owner.", "Press y to confirm; Enter or Esc cancels.")
		case badges.Reset:
			lines = append(lines, m.resetPrompt(v.Session)...)
			lines = append(lines, "> "+typed)
		default:
			top = max(0, min(top, len(m.rows)-page))
			if cursor < top {
				top = cursor
			}
			if cursor >= top+page {
				top = cursor - page + 1
			}
			for i := top; i < min(top+page, len(m.rows)); i++ {
				prefix := "  "
				if i == cursor {
					prefix = "> "
				}
				lines = append(lines, prefix+m.rows[i].text)
			}
			lines = append(lines, "Arrows / PgUp / PgDn / Home / End / Enter / Esc")
		}
		image := frame(cols, lines)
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
			switch key {
			case "\x1b[A", "\x1bOA":
				cursor = max(0, cursor-1)
			case "\x1b[B", "\x1bOB":
				cursor = min(len(m.rows)-1, cursor+1)
			case "\x1b[5~":
				cursor = max(0, cursor-page)
			case "\x1b[6~":
				cursor = min(len(m.rows)-1, cursor+page)
			case "\x1b[H", "\x1bOH", "\x1b[1~", "\x1b[7~":
				cursor = 0
			case "\x1b[F", "\x1bOF", "\x1b[4~", "\x1b[8~":
				cursor = len(m.rows) - 1
			default:
				if !enter {
					continue
				}
				selected := m.rows[cursor].change
				switch selected.Action {
				case badges.Swap, badges.Reset:
					pending = selected
				case badges.Pin, badges.Unpin:
					return selected, nil
				default:
					if cursor == len(m.rows)-1 {
						return choice, nil
					}
				}
			}
		}
	}
}
