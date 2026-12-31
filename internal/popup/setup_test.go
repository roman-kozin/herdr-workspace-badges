package popup

import (
	"fmt"
	"strings"
	"testing"
)

func TestSetupCentered(t *testing.T) {
	lines := []string{"Add badge markers to sidebar rows.", "Keep your existing settings.", "Create the Herdr config file.",
		"Shortcut unchanged: existing keys not verified.", "Refresh badges and reload this session."}
	for _, bounds := range [][2]int{{52, 12}, {56, 16}} {
		width, height := bounds[0], bounds[1]
		t.Run(fmt.Sprintf("%dx%d", width, height), func(t *testing.T) {
			tty := &fakeTTY{width: width, height: height, keys: []string{"\r"}}
			apply, err := SetupPrompt(tty, lines, true)
			if !apply || err != nil {
				t.Fatalf("apply=%t err=%v", apply, err)
			}
			rows := strings.Split(strings.TrimPrefix(tty.output.String(), "\x1b[H\x1b[2J"), "\r\n")
			want := append(append([]string{"Workspace Badges Setup", ""}, lines...), "", "Enter: Apply   Esc: Cancel")
			if len(rows) != len(want) {
				t.Fatalf("rows=%q", rows)
			}
			for i, line := range want {
				if line != "" {
					line = strings.Repeat(" ", (width-len(line))/2) + line
				}
				if rows[i] != line {
					t.Errorf("row %d=%q want %q", i, rows[i], line)
				}
			}
		})
	}
}

func TestSetupWrapAndBounds(t *testing.T) {
	warning := "Config written; Refresh completed. Herdr reported a partial reload."
	row := centerSetupLines(52, []string{"\x1b[38;2;1;2;3m界\x1b[0m"})[0]
	if !strings.HasPrefix(row, strings.Repeat(" ", 25)+"\x1b") {
		t.Fatalf("ANSI/Unicode layout: %q", row)
	}
	tty := &fakeTTY{width: 52, height: 12, keys: []string{"\n"}}
	if apply, err := SetupPrompt(tty, []string{warning}, false); apply || err != nil {
		t.Fatalf("apply=%t err=%v", apply, err)
	}
	output := strings.Join(strings.Fields(tty.output.String()), " ")
	if !strings.Contains(output, warning) {
		t.Fatalf("lost outcome: %q", output)
	}
	for _, bounds := range [][2]int{{51, 12}, {52, 11}, {52, 12}} {
		tty := &fakeTTY{width: bounds[0], height: bounds[1], keys: []string{"\r"}}
		// Five repeated long lines exceed the viewport only after wrapping.
		apply, err := SetupPrompt(tty, []string{warning, warning, warning, warning, warning}, false)
		if apply || err == nil || !strings.Contains(err.Error(), warning) || tty.reads != 0 || tty.restored != 1 {
			t.Fatalf("bounds=%v apply=%t err=%v reads=%d restored=%d", bounds, apply, err, tty.reads, tty.restored)
		}
		apply, err = SetupPrompt(tty, []string{warning, warning, warning, warning, warning}, true)
		if apply || err == nil || tty.reads != 0 {
			t.Fatalf("bounds=%v accepted invisible preview", bounds)
		}
	}
}

type setupResizeTTY struct {
	fakeTTY
	newWidth int
}

func (t *setupResizeTTY) ReadKey() (string, error) {
	key, err := t.fakeTTY.ReadKey()
	if t.reads == 1 {
		t.width = t.newWidth
	}
	return key, err
}

func TestSetupDiscardsEnterDuringResize(t *testing.T) {
	for _, width := range []int{51, 52} {
		tty := &setupResizeTTY{fakeTTY: fakeTTY{width: 56, height: 16, keys: []string{"\r", "\x1b"}}, newWidth: width}
		apply, err := SetupPrompt(tty, []string{"Add badge markers to sidebar rows."}, true)
		if apply || (err != nil) != (width == 51) || tty.restored != 1 {
			t.Fatalf("width=%d apply=%t err=%v", width, apply, err)
		}
		if width == 52 && (tty.reads != 2 || strings.Count(tty.output.String(), "Escape") != 0 || strings.Count(tty.output.String(), "Enter: Apply") != 2) {
			t.Fatalf("preview not redrawn: %q", tty.output.String())
		}
	}
}
