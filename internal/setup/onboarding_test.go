package setup

import (
	"bytes"
	"strings"
	"testing"

	"github.com/roman-kozin/herdr-workspace-badges/internal/doctor"
)

func TestSetupMissingRows(t *testing.T) {
	for _, input := range []string{
		"# keep\n[ui]\nsound = false # keep\n[ui.toast]\ndelivery = 'off'\n",
		"[ui.sidebar.agents]",
		"[ui.sidebar.spaces]\r\n# keep\r\n",
		"note = '''\n[ui.sidebar.spaces]\n'''\n",
	} {
		got, _, err := Preview([]byte(input), ModeSetup)
		if strings.Contains(input, "'''") {
			// The legacy layout reader can refuse a header-like line; it may
			// never change the quoted value.
			if err != nil {
				continue
			}
		}
		if err != nil || len(doctor.CheckTOML(got)) != 0 {
			t.Fatalf("preview %q: %v; %s", input, err, got)
		}
		for _, line := range strings.Split(input, "\n") {
			if !bytes.Contains(got, []byte(line)) {
				t.Fatalf("lost original line %q", line)
			}
		}
		again, _, err := Preview(got, ModeSetup)
		if err != nil || !bytes.Equal(again, got) {
			t.Fatalf("repeat changed candidate: %v", err)
		}
	}
}

func TestSetupMissingRowsRefusesAmbiguousInput(t *testing.T) {
	for _, input := range []string{
		"ui = { sound = false }",
		"ui.sound = false",
		"[[ui.sidebar.spaces]]",
		"[ui.sidebar.spaces]\nrows = false",
		"[ui]\nsound = false\nsound = true",
	} {
		if got, _, err := Preview([]byte(input), ModeSetup); err == nil || got != nil {
			t.Fatalf("accepted %q: %s (%v)", input, got, err)
		}
	}
}
