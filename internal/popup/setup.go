package popup

import (
	"errors"
	"io"
)

// SetupPrompt restores the terminal before returning consent to a writer.
// Dismissal is a separate prompt so Enter cannot accept both screens.
func SetupPrompt(t Terminal, lines []string, consent bool) (bool, error) {
	return prompt(t, "Workspace Badges Setup", lines, consent)
}

func CleanupResult(t Terminal, lines []string) error {
	_, err := prompt(t, "Workspace Badges Cleanup", lines, false)
	return err
}

func prompt(t Terminal, title string, lines []string, consent bool) (apply bool, err error) {
	restore, err := t.Enter()
	if restore != nil {
		defer func() {
			if failure := restore(); failure != nil {
				apply = false
				err = errors.Join(err, failure)
			}
		}()
	}
	if err != nil {
		return false, err
	}
	if restore == nil {
		return false, errors.New("terminal restoration unavailable")
	}
	footer := "Enter: Close"
	if consent {
		footer = "A: Apply   Esc: Cancel"
	}
	for {
		cols, rows, err := t.Size()
		if err != nil {
			return false, err
		}
		if cols < 52 || rows < 12 {
			return false, errors.New("terminal too small for " + title)
		}
		image, err := frame(min(cols, 120), min(rows, 64), append(append([]string{title, ""}, lines...), "", footer))
		if err != nil {
			return false, err
		}
		if n, err := io.WriteString(t, image); err != nil {
			return false, err
		} else if n != len(image) {
			return false, io.ErrShortWrite
		}
		key, err := t.ReadKey()
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if consent {
			if key == "a" || key == "A" {
				return true, nil
			}
			if key == "\x1b" {
				return false, nil
			}
		} else if key == "\r" || key == "\n" {
			return false, nil
		}
	}
}
