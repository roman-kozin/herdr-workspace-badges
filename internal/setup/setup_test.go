package setup

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

func markerRow(trailing ...string) string {
	tokens := []string{`"state_icon"`}
	for i, color := range colors {
		tokens = append(tokens, fmt.Sprintf(`{ token = "$wsb_%02d", fg = "%s" }`, i+1, color))
	}
	for _, name := range trailing {
		tokens = append(tokens, fmt.Sprintf("%q", name))
	}
	return "[" + strings.Join(tokens, ", ") + "]"
}

// goldenUnmarked mirrors the pinned Herdr v0.9.5 defaults: spaces rows
// [state_icon, workspace] / [branch, git_status]; agents rows [state_icon,
// machine, workspace, tab] / [agent] (src/config/sidebar.rs Default impls,
// src/main.rs:355,366 at commit 2ecf19a9).
const goldenUnmarked = `
[ui.sidebar.spaces]
rows = [["state_icon", "workspace"], ["branch", "git_status"]]

[ui.sidebar.agents]
rows = [["state_icon", "machine", "workspace", "tab"], ["agent"]]
`

var standard = fmt.Sprintf(`
[ui.sidebar.spaces]
rows = [%s, ["branch", "git_status"]]

[ui.sidebar.agents]
rows = [%s, ["agent"]]
`, markerRow("workspace"), markerRow("machine", "workspace", "tab"))

func TestPreviewStandardIsStableInBothModes(t *testing.T) {
	for _, mode := range []Mode{ModeSetup, ModeResetup} {
		candidate, lines, err := Preview([]byte(standard), mode)
		if err != nil {
			t.Fatalf("mode=%d: %v", mode, err)
		}
		if string(candidate) != standard {
			t.Errorf("mode=%d: standard config rewritten:\n%s", mode, candidate)
		}
		for _, line := range lines {
			if !strings.Contains(line, "KEEP") {
				t.Errorf("mode=%d: expected KEEP, got %q", mode, line)
			}
		}
	}
}

func TestSetupInsertsOnlyIntoProvenGoldenLayout(t *testing.T) {
	candidate, lines, err := Preview([]byte(goldenUnmarked), ModeSetup)
	if err != nil {
		t.Fatal(err)
	}
	out := string(candidate)
	if strings.Count(out, `$wsb_01`) != 2 || strings.Count(out, `$wsb_08`) != 2 {
		t.Fatalf("markers not inserted into both sections:\n%s", out)
	}
	if !strings.Contains(out, `"state_icon", { token = "$wsb_01"`) {
		t.Errorf("markers not placed after state_icon:\n%s", out)
	}
	for _, keep := range []string{`"branch", "git_status"`, `"machine", "workspace", "tab"`, `["agent"]`} {
		if !strings.Contains(out, keep) {
			t.Errorf("lost %q:\n%s", keep, out)
		}
	}
	for _, line := range lines {
		if !strings.Contains(line, "INSERT") {
			t.Errorf("expected INSERT lines, got %q", line)
		}
	}
	// Idempotence: Setup on the result keeps everything; Resetup too.
	again, _, err := Preview(candidate, ModeSetup)
	if err != nil || string(again) != out {
		t.Fatalf("setup not idempotent: %v", err)
	}
	third, _, err := Preview(candidate, ModeResetup)
	if err != nil || string(third) != out {
		t.Fatalf("resetup unstable after setup: %v", err)
	}
}

func TestSetupKeepsExistingCustomLayoutsUntouched(t *testing.T) {
	custom := `[ui.sidebar.spaces]
rows = [["state_icon", { token = "$wsb_03", fg = "#FF8C32" }, "workspace", "git_status"], ["branch"]]

[ui.sidebar.agents]
rows = [[{ token = "$wsb_01", fg = "#000000" }, "state_icon", "machine", "workspace", "tab"], ["agent"]]
`
	candidate, lines, err := Preview([]byte(custom), ModeSetup)
	if err != nil {
		t.Fatal(err)
	}
	if string(candidate) != custom {
		t.Fatalf("setup touched a custom layout:\n%s", candidate)
	}
	for _, line := range lines {
		if !strings.Contains(line, "KEEP") {
			t.Errorf("custom layout planned an edit: %q", line)
		}
	}
}

func TestResetupRestylesAndPlacesAfterUniqueStateIcon(t *testing.T) {
	messy := `[ui.sidebar.spaces]
# comment kept
rows = [["git_status", "$wsb_05", "state_icon", "$wsb_01", "workspace"], ["branch"]]

[ui.sidebar.agents]
rows = [[{ token = "$wsb_02", fg = "#123123" }, "state_icon", "machine", "workspace", "tab"], ["agent"]]
`
	candidate, _, err := Preview([]byte(messy), ModeResetup)
	if err != nil {
		t.Fatal(err)
	}
	out := string(candidate)
	if !strings.Contains(out, `# comment kept`) || !strings.Contains(out, `"git_status"`) ||
		!strings.Contains(out, `"branch"`) || !strings.Contains(out, `"machine", "workspace", "tab"`) {
		t.Fatalf("other elements lost:\n%s", out)
	}
	if strings.Contains(out, "#123123") {
		t.Fatal("custom marker fg survived resetup")
	}
	first := strings.Index(out, `"state_icon", { token = "$wsb_01"`)
	if first < 0 {
		t.Fatalf("block not after state_icon:\n%s", out)
	}
	// Stable on repetition.
	again, _, err := Preview(candidate, ModeResetup)
	if err != nil || string(again) != out {
		t.Fatalf("resetup not idempotent: %v", err)
	}
}

func TestResetupAdjacentMarkersPreserveOtherBytes(t *testing.T) {
	for _, tc := range []struct{ name, row, want string }{
		{"leading multiline", "[ \"$wsb_01\",\r\n\t'$wsb_02',  'branch' ]", "[ \r\n\t  'branch' ]"},
		{"all markers with trailing comma", `[ "$wsb_01", "$wsb_02", ]`, `[   ]`},
		{"middle and trailing", `[ 'branch',"$wsb_01",'$wsb_02', { token = "git_status", fg = "#123123" }, "$wsb_08", ]`, `[ 'branch', { token = "git_status", fg = "#123123" } , ]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := "# keep\r\n[ui.sidebar.spaces]\r\nrows = [[\"state_icon\""
			suffix := "] # keep here\r\n[ui.sidebar.agents]\r\nrows = [" + markerRow("workspace") + "]\r\n[ui.sidebar.agents.rows_by_agent]\r\n'agent' = [" + markerRow("tab") + "] # keep override\r\n"
			in := prefix + `,"$wsb_08", 'workspace'], ` + tc.row + suffix
			want := prefix + ", " + markerBlock() + `, 'workspace'], ` + tc.want + suffix
			got, _, err := Preview([]byte(in), ModeResetup)
			if err != nil || string(got) != want {
				t.Fatalf("err=%v\ngot:  %q\nwant: %q", err, got, want)
			}
			if err := ValidateCandidate(got); err != nil {
				t.Fatal(err)
			}
			again, _, err := Preview(got, ModeResetup)
			if err != nil || string(again) != want {
				t.Fatalf("repeat was not a byte-exact no-op: %v", err)
			}
		})
	}
}

func TestApplySplicesRejectsInvalidSpans(t *testing.T) {
	for _, edits := range [][]splice{
		{{0, 3, ""}, {1, 2, ""}}, {{-1, 0, ""}}, {{3, 5, ""}}, {{2, 1, ""}},
	} {
		if _, err := applySplices("abc", edits); !errors.Is(err, ErrAmbiguousDoc) {
			t.Fatalf("edits=%v err=%v", edits, err)
		}
	}
}

func TestManualRefusals(t *testing.T) {
	cases := map[string]string{
		"unmarked non-golden": "[ui.sidebar.spaces]\nrows = [[\"git_status\"]]\n[ui.sidebar.agents]\nrows = []\n",
		"comment in rows":     "[ui.sidebar.spaces]\nrows = [\n  # inline\n  [\"state_icon\", \"workspace\"], [\"branch\", \"git_status\"]]\n[ui.sidebar.agents]\nrows = []\n",
		"multiline string":    "[ui.sidebar.spaces]\nrows = [\n  \"\"\"\n  x\n  \"\"\"\n]\n[ui.sidebar.agents]\nrows = []\n",
		"invalid toml":        "[broken",
	}
	for name, data := range cases {
		for _, mode := range []Mode{ModeSetup, ModeResetup} {
			t.Run(name+"/"+fmt.Sprint(mode), func(t *testing.T) {
				if _, _, err := Preview([]byte(data), mode); !errors.Is(err, ErrAmbiguousDoc) && !errors.Is(err, ErrInvalidTOML) {
					t.Fatalf("err=%v", err)
				}
			})
		}
	}
	// Resetup needs exactly one state_icon per section.
	dupIcon := strings.Replace(goldenUnmarked, `"state_icon", "workspace"`, `"state_icon", "state_icon", "workspace"`, 1)
	if _, _, err := Preview([]byte(dupIcon), ModeResetup); !errors.Is(err, ErrAmbiguousDoc) {
		t.Fatalf("duplicate state_icon accepted: %v", err)
	}
	noIcon := strings.Replace(goldenUnmarked, `"state_icon", `, "", 1)
	if _, _, err := Preview([]byte(noIcon), ModeResetup); !errors.Is(err, ErrAmbiguousDoc) {
		t.Fatalf("missing state_icon accepted: %v", err)
	}
	// Unmarked overrides have no proven template: manual, not guessed.
	override := goldenUnmarked + "\n[ui.sidebar.agents.rows_by_agent]\nclaude = [[\"state_icon\", \"machine\", \"workspace\", \"tab\"]]\n"
	if _, _, err := Preview([]byte(override), ModeSetup); !errors.Is(err, ErrAmbiguousDoc) {
		t.Fatalf("unmarked override guessed: %v", err)
	}
}

func TestOverrideOrdinalsSortedCaseSensitive(t *testing.T) {
	wrong := strings.Replace(markerRow("workspace"), fmt.Sprintf(`fg = "%s" }`, colors[7]), `fg = "#000000" }`, 1)
	data := standard + "\n[ui.sidebar.agents.rows_by_agent]\nZed = [" + wrong + "]\natlas = [" + markerRow("machine", "workspace", "tab") + "]\n"
	candidate, lines, err := Preview([]byte(data), ModeResetup)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "RESTYLE ui.sidebar.agents.rows_by_agent #1") {
		t.Errorf("Zed not restyled first:\n%s", joined)
	}
	if strings.Contains(joined, "Zed") || strings.Contains(joined, "atlas") {
		t.Errorf("arbitrary override keys disclosed:\n%s", joined)
	}
	if strings.Contains(string(candidate), "#000000") {
		t.Error("override fg not restored")
	}
}

func TestGoldenProvenanceHash(t *testing.T) {
	skeleton := string(StandardSkeleton())
	sum := sha256.Sum256([]byte(skeleton))
	// Recorded provenance hash of the skeleton bytes; any edit invalidates it.
	const recorded = "a7db0a1666bae6f0605c0fbd217c50e5ffde616a8455e2b00d96dd8446e30f7c"
	if fmt.Sprintf("%x", sum) != recorded {
		t.Fatalf("skeleton hash %x != recorded %s", sum, recorded)
	}
	if !strings.Contains(skeleton, "src/main.rs:355,366") {
		t.Fatal("provenance comment missing")
	}
	// The skeleton body must decode to the pinned default layouts.
	rows, err := parseRowsForTest([]byte(skeleton))
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(rows) != fmt.Sprint([][]string{{"state_icon", "workspace"}, {"branch", "git_status"}, {"state_icon", "machine", "workspace", "tab"}, {"agent"}}) {
		t.Fatalf("skeleton differs from pinned defaults: %v", rows)
	}
}

func parseRowsForTest(data []byte) ([][]string, error) {
	doc, err := parseDocument(data)
	if err != nil {
		return nil, err
	}
	var out [][]string
	for _, section := range doc.sections {
		lines := splitLines(doc.raw)
		line := lines[section.header]
		eq := strings.Index(line.text, "=")
		pos := line.start + eq + 1
		for doc.raw[pos] == ' ' || doc.raw[pos] == '\t' {
			pos++
		}
		valueEnd, ok := valueSpan(doc.raw, pos)
		if !ok {
			return nil, ErrAmbiguousDoc
		}
		for _, row := range innerArraySpans(doc.raw, pos, valueEnd) {
			var names []string
			for _, tok := range tokenSpans(doc.raw, row[0], row[1]) {
				names = append(names, tokenLabel(doc.raw[tok[0]:tok[1]]))
			}
			out = append(out, names)
		}
	}
	return out, nil
}

func TestValidateCandidateGuards(t *testing.T) {
	if err := ValidateCandidate([]byte("[broken")); !errors.Is(err, ErrInvalidTOML) {
		t.Fatalf("invalid TOML: %v", err)
	}
	rows := make([]string, 0, 17)
	for i := range 17 {
		rows = append(rows, fmt.Sprintf("[%q]", i))
	}
	over := "[ui.sidebar.spaces]\nrows = [" + strings.Join(rows, ",") + "]\n[ui.sidebar.agents]\nrows = []\n"
	if err := ValidateCandidate([]byte(over)); !errors.Is(err, ErrOverLimit) {
		t.Fatalf("row limit: %v", err)
	}
	fits := "[ui.sidebar.spaces]\nrows = [" + strings.Join(rows[:16], ",") + "]\n[ui.sidebar.agents]\nrows = []\n"
	if err := ValidateCandidate([]byte(fits)); err != nil {
		t.Fatalf("16 rows refused: %v", err)
	}
}

// TestPreviewFuzzInvariants exercises deterministic pseudo-random documents:
// no panics, structural validity of every accepted candidate, byte-stable
// re-preview and preserved comments.
func TestPreviewFuzzInvariants(t *testing.T) {
	rng := rand.New(rand.NewSource(46_03))
	tokens := []string{`"state_icon"`, `"$wsb_01"`, `{ token = "$wsb_03", fg = "#FF8C32" }`, `"workspace"`, `"git_status"`, `"machine"`, `"tab"`, `"agent"`, `"branch"`, `"$foreign_key"`, `{ token = "$wsb_08", fg = "#FF5252" }`}
	for iteration := range 300 {
		rowCount := 1 + rng.Intn(3)
		rows := make([]string, 0, rowCount)
		for i := 0; i < rowCount; i++ {
			tokenCount := 1 + rng.Intn(6)
			toks := make([]string, 0, tokenCount)
			for j := 0; j < tokenCount; j++ {
				toks = append(toks, tokens[rng.Intn(len(tokens))])
			}
			rows = append(rows, "["+strings.Join(toks, ", ")+"]")
		}
		comment := ""
		if rng.Intn(2) == 0 {
			comment = "# fuzz comment " + fmt.Sprint(iteration) + "\n"
		}
		data := comment + "[ui.sidebar.spaces]\nrows = [" + strings.Join(rows, ", ") + "]\n\n[ui.sidebar.agents]\nrows = [[]]\n"
		for _, mode := range []Mode{ModeSetup, ModeResetup} {
			candidate, _, err := Preview([]byte(data), mode)
			if err != nil {
				if !errors.Is(err, ErrAmbiguousDoc) && !errors.Is(err, ErrInvalidTOML) {
					t.Fatalf("iteration=%d mode=%d unexpected err=%v data=%s", iteration, mode, err, data)
				}
				continue
			}
			if err := validateShape(candidate); err != nil {
				t.Fatalf("iteration=%d mode=%d invalid candidate: %v\n%s", iteration, mode, err, candidate)
			}
			again, _, err := Preview(candidate, mode)
			if err != nil || string(again) != string(candidate) {
				t.Fatalf("iteration=%d mode=%d unstable preview: %v", iteration, mode, err)
			}
			if comment != "" && !strings.Contains(string(candidate), comment) {
				t.Fatalf("iteration=%d comment lost:\n%s", iteration, candidate)
			}
		}
	}
}
