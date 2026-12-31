package popup

import (
	"errors"
	"fmt"
	"io"
	"strings"
)

// SetupPrompt restores the terminal before returning consent to a writer.
// Dismissal is a separate prompt so Enter cannot accept both screens.
func SetupPrompt(t Terminal, lines []string, consent bool) (bool, error) {
	return prompt(t, "Workspace Badges Setup", lines, consent, true)
}

func CleanupResult(t Terminal, lines []string) error {
	_, err := prompt(t, "Workspace Badges Cleanup", lines, false, false)
	return err
}

func prompt(t Terminal, title string, lines []string, consent, center bool) (apply bool, err error) {
	if center && !consent {
		defer func() {
			if err != nil {
				err = fmt.Errorf("%s: %w", strings.Join(lines, " "), err)
			}
		}()
	}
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
		footer = "Enter: Apply   Esc: Cancel"
	}
	for {
		cols, rows, err := t.Size()
		if err != nil {
			return false, err
		}
		if cols < 52 || rows < 12 {
			return false, errors.New("terminal too small for " + title)
		}
		width := min(cols, 120)
		content := append(append([]string{title, ""}, lines...), "", footer)
		if center {
			content = centerSetupLines(width, content)
		}
		image, err := frame(width, min(rows, 64), content)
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
			if key == "\r" || key == "\n" {
				currentCols, currentRows, err := t.Size()
				if err != nil {
					return false, err
				}
				if currentCols != cols || currentRows != rows {
					continue // Discard Enter for a preview drawn at a different size.
				}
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

func centerSetupLines(width int, lines []string) []string {
	var centered []string
	add := func(line string) {
		if line != "" {
			line = strings.Repeat(" ", max(0, (width-cells(line))/2)) + line
		}
		centered = append(centered, line)
	}
	for _, line := range lines {
		if cells(line) < width {
			add(line)
			continue
		}
		// Leave the final column free, as frame does. An oversized word
		// remains intact so frame rejects it rather than clipping it.
		var row string
		for _, word := range strings.Fields(line) {
			if row == "" {
				row = word
			} else if cells(row)+1+cells(word) < width {
				row += " " + word
			} else {
				add(row)
				row = word
			}
		}
		add(row)
	}
	return centered
}
