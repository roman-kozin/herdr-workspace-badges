package setup

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/pelletier/go-toml/v2"
	"testing"

	"github.com/roman-kozin/herdr-workspace-badges/internal/doctor"
)

const standard = `
[ui.sidebar.spaces]
rows = [["state_icon", {"token" = "$wsb_01", "fg" = "#4D9FFF"}, {"token" = "$wsb_02", "fg" = "#43D17A"}, {"token" = "$wsb_03", "fg" = "#FF8C32"}, {"token" = "$wsb_04", "fg" = "#AE7AFF"}, {"token" = "$wsb_05", "fg" = "#FFD43B"}, {"token" = "$wsb_06", "fg" = "#FF62C0"}, {"token" = "$wsb_07", "fg" = "#20D9E5"}, {"token" = "$wsb_08", "fg" = "#FF5252"}, "workspace"], ["branch", "git_status"]]

[ui.sidebar.agents]
rows = [["state_icon", {"token" = "$wsb_01", "fg" = "#4D9FFF"}, {"token" = "$wsb_02", "fg" = "#43D17A"}, {"token" = "$wsb_03", "fg" = "#FF8C32"}, {"token" = "$wsb_04", "fg" = "#AE7AFF"}, {"token" = "$wsb_05", "fg" = "#FFD43B"}, {"token" = "$wsb_06", "fg" = "#FF62C0"}, {"token" = "$wsb_07", "fg" = "#20D9E5"}, {"token" = "$wsb_08", "fg" = "#FF5252"}, "machine", "workspace", "tab"], ["agent"]]
`

func TestPlanStandardIsIdempotent(t *testing.T) {
	plans, err := Plan([]byte(standard))
	if err != nil {
		t.Fatal(err)
	}
	if len(plans) != 2 {
		t.Fatalf("plans=%d", len(plans))
	}
	for _, plan := range plans {
		if plan.Changed() {
			t.Errorf("%s: already-standard layout reports an edit", plan.Path)
		}
	}
	// Replanning a produced candidate must not create new work.
	again, err := Plan([]byte(standard))
	if err != nil || len(again) != len(plans) {
		t.Fatalf("replan: %v", err)
	}
	for i := range again {
		if again[i].Changed() != plans[i].Changed() {
			t.Errorf("%s: replan differs", again[i].Path)
		}
	}
}

func TestPlanCustomLayoutReplacesWithExactTokens(t *testing.T) {
	data := `[ui.sidebar.spaces]
rows = [["git_status"]]
[ui.sidebar.agents]
rows = [["state_icon"]]
`
	plans, err := Plan([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	for _, plan := range plans {
		if !plan.Changed() || plan.Target == nil {
			t.Fatalf("%s: custom layout kept", plan.Path)
		}
		var seen [8]bool
		for n, row := range plan.Target {
			if n == 0 && row[0].Name != "state_icon" {
				t.Errorf("%s: state_icon not first", plan.Path)
			}
			start := 1
			if n > 0 {
				start = 0
			}
			for _, token := range row[start:] {
				for i := range colors {
					if token.Name == fmt.Sprintf("$wsb_%02d", i+1) {
						if seen[i] {
							t.Errorf("%s: marker repeated", plan.Path)
						}
						seen[i] = true
						if token.FG == nil || *token.FG != colors[i] {
							t.Errorf("%s: wrong palette for %s", plan.Path, token.Name)
						}
					}
				}
			}
		}
		for i := range seen {
			if !seen[i] {
				t.Errorf("%s: marker %d missing from target", plan.Path, i+1)
			}
		}
	}
}

func TestPlanOverridesSortedAndIndependent(t *testing.T) {
	data := standard + `
[ui.sidebar.agents.rows_by_agent]
zebra = [["custom"]]
atlas = [[{"token" = "$wsb_03", "fg" = "#FF8C32"}, "workspace"]]
`
	plans, err := Plan([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	if len(plans) != 4 {
		t.Fatalf("plans=%d want base layouts plus both overrides", len(plans))
	}
	if plans[2].Override != 1 || plans[2].Path != "ui.sidebar.agents.rows_by_agent" || !strings.Contains(data, "atlas") {
		t.Fatalf("override order: %+v", plans[2])
	}
	if !plans[3].Changed() {
		t.Error("non-standard override kept")
	}
	// An already-standard override produces no edit; base sections stay planned.
	data = standard + "\n[ui.sidebar.agents.rows_by_agent]\natlas = [" + marshalRow(t, targetRows([]string{"agent"}, "machine", "workspace", "tab")[0]) + ", [\"agent\"]]\n"
	plans, err = Plan([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	if plans[2].Changed() {
		t.Error("standard override reported an edit")
	}
}

func marshalRow(t *testing.T, row []doctor.Token) string {
	t.Helper()
	parts := make([]string, 0, len(row))
	for _, token := range row {
		if token.FG == nil {
			parts = append(parts, fmt.Sprintf("%q", token.Name))
			continue
		}
		parts = append(parts, fmt.Sprintf("{ token = %q, fg = %q }", token.Name, *token.FG))
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

func TestPlanRefusals(t *testing.T) {
	cases := map[string][]byte{
		"invalid TOML":     []byte("[broken"),
		"missing ui":       []byte("[terminal]\ndefault_shell = \"/bin/sh\"\n"),
		"missing sidebar":  []byte("[ui]\n"),
		"scalar rows":      []byte("[ui.sidebar.spaces]\nrows = 3\n[ui.sidebar.agents]\nrows = []\n"),
		"row element":      []byte("[ui.sidebar.spaces]\nrows = [[3]]\n[ui.sidebar.agents]\nrows = []\n"),
		"styled token":     []byte("[ui.sidebar.spaces]\nrows = [[{\"fg\" = \"#fff\"}]]\n[ui.sidebar.agents]\nrows = []\n"),
		"seventeen rows":   byteRows(t, 17, 1),
		"seventeen tokens": byteRows(t, 1, 17),
	}
	for name, input := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Plan(input)
			if !errors.Is(err, ErrInvalidTOML) && !errors.Is(err, ErrOverLimit) {
				t.Fatalf("err=%v", err)
			}
		})
	}
	// Sixteen rows and sixteen tokens are within native limits and plan fine.
	if _, err := Plan(byteRows(t, 16, 1)); err != nil {
		t.Fatal(err)
	}
	if _, err := Plan(byteRows(t, 1, 16)); err != nil {
		t.Fatal(err)
	}
}

func byteRows(t *testing.T, rows, tokens int) []byte {
	t.Helper()
	row := make([]string, 0, tokens)
	for i := range tokens {
		row = append(row, fmt.Sprintf("\"t%02d\"", i))
	}
	body := make([]string, 0, rows)
	for range rows {
		body = append(body, "["+strings.Join(row, ", ")+"]")
	}
	return []byte(fmt.Sprintf("[ui.sidebar.spaces]\nrows = [%s]\n[ui.sidebar.agents]\nrows = []\n", strings.Join(body, ", ")))
}

func TestPlanIgnoresForeignSections(t *testing.T) {
	data := "[theme]\nname = \"custom\"\n\n[ui.keys]\nsave = \"ctrl+s\"\n" + standard
	plans, err := Plan([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	if len(plans) != 2 {
		t.Fatalf("foreign keys changed projection count: %d", len(plans))
	}
}

func TestPlanRowsByAgentShape(t *testing.T) {
	for _, input := range []string{
		"[ui.sidebar.agents]\nrows = []\nrows_by_agent = 42\n",
		"[ui.sidebar.agents]\nrows = []\nrows_by_agent = []\n",
	} {
		data := "[ui.sidebar.spaces]\nrows = []\n" + input
		if _, err := Plan([]byte(data)); !errors.Is(err, ErrInvalidTOML) {
			t.Errorf("%q: err=%v", data, err)
		}
	}
	// A scalar override value is refused even when rows_by_agent is a table.
	data := "[ui.sidebar.spaces]\nrows = []\n[ui.sidebar.agents]\nrows = []\n[ui.sidebar.agents.rows_by_agent]\nclaude = 42\n"
	if _, err := Plan([]byte(data)); !errors.Is(err, ErrInvalidTOML) {
		t.Fatalf("scalar override: err=%v", err)
	}
}

func TestPlanExactMarkerNames(t *testing.T) {
	data := `[ui.sidebar.spaces]
rows = [["$wsb_010"]]
[ui.sidebar.agents]
rows = []
`
	plans, err := Plan([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	seen := false
	for _, token := range plans[0].Current[0] {
		if token.Name == "$wsb_01" {
			seen = true
		}
	}
	if seen {
		t.Error("$wsb_010 matched as $wsb_01")
	}
}

func TestPlanOverrideOrderIsCaseSensitiveAndOrdinalBound(t *testing.T) {
	data := "[ui.sidebar.spaces]\nrows = []\n[ui.sidebar.agents]\nrows = []\n" +
		"[ui.sidebar.agents.rows_by_agent]\nAtlas = [[\"atlas-row\"]]\natlas = [[\"lower-atlas-row\"]]\n"
	plans, err := Plan([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	if len(plans) != 4 {
		t.Fatalf("plans=%d", len(plans))
	}
	if plans[2].Override != 1 || len(plans[2].Current) != 1 || plans[2].Current[0][0].Name != "atlas-row" {
		t.Errorf("uppercase key must sort first and keep its own rows: %+v", plans[2])
	}
	if plans[3].Override != 2 || plans[3].Current[0][0].Name != "lower-atlas-row" {
		t.Errorf("lowercase key must follow: %+v", plans[3])
	}
}

func TestPlanBaseSectionsIndependentOfOverrides(t *testing.T) {
	data := standard + "\n[ui.sidebar.agents.rows_by_agent]\nclaude = [[\"custom\"]]\n"
	plans, err := Plan([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	if len(plans) != 3 {
		t.Fatalf("plans=%d", len(plans))
	}
	if plans[0].Changed() || plans[1].Changed() {
		t.Error("standard base sections must stay Keep while overrides change")
	}
	if !plans[2].Changed() {
		t.Error("non-standard override kept")
	}
}

func TestDecodeStyledRejectsMalformedFields(t *testing.T) {
	cases := []string{
		`{"token" = 42}`,
		`{"fg" = "#fff"}`,
		`{"token" = "x", "fg" = 42}`,
		`{"token" = "x", "rules" = 42}`,
		`{"token" = "x", "rules" = [42]}`,
		`{"token" = "x", "rules" = [{"fg" = 42}]}`,
	}
	for _, raw := range cases {
		var value map[string]any
		if err := toml.Unmarshal([]byte("v = "+raw), &value); err != nil {
			t.Skipf("fixture not TOML: %v", err)
		}
		if _, ok := decodeStyled(value["v"].(map[string]any)); ok {
			t.Errorf("accepted malformed token %s", raw)
		}
	}
}

func TestPlanRulesLimit(t *testing.T) {
	rules := func(n int) string {
		items := make([]string, 0, n)
		for range n {
			items = append(items, `{ fg = "#fff" }`)
		}
		return "[" + strings.Join(items, ", ") + "]"
	}
	data := func(rulesValue string) []byte {
		return []byte("[ui.sidebar.spaces]\nrows = [[{ token = \"x\", rules = " + rulesValue + " }]]\n[ui.sidebar.agents]\nrows = []\n")
	}
	if _, err := Plan(data(rules(16))); err != nil {
		t.Fatalf("16 rules refused: %v", err)
	}
	if _, err := Plan(data(rules(17))); !errors.Is(err, ErrOverLimit) {
		t.Fatalf("17 rules: err=%v", err)
	}
}

// TargetComposition pins the approved layout contract: marker order, palette,
// trailing elements and second rows follow docs/SPECIFICATION.md and the
// normative doctor fixture.
func TestTargetCompositionMatchesSpecification(t *testing.T) {
	spaces := targetRows([]string{"branch", "git_status"}, "workspace")
	wantNames := [][]string{
		{"state_icon", "$wsb_01", "$wsb_02", "$wsb_03", "$wsb_04", "$wsb_05", "$wsb_06", "$wsb_07", "$wsb_08", "workspace"},
		{"branch", "git_status"},
	}
	if len(spaces) != len(wantNames) {
		t.Fatalf("spaces rows=%d", len(spaces))
	}
	for r, want := range wantNames {
		if len(spaces[r]) != len(want) {
			t.Fatalf("spaces row %d: %d tokens", r, len(spaces[r]))
		}
		for c, name := range want {
			token := spaces[r][c]
			if token.Name != name {
				t.Errorf("spaces[%d][%d]=%q want %q", r, c, token.Name, name)
			}
			if name[:4] == "$wsb" && token.FG == nil {
				t.Errorf("spaces[%d][%d]: missing palette", r, c)
			} else if name[:4] == "$wsb" {
				slot, _ := strconv.Atoi(name[5:])
				if slot >= 1 && slot <= 8 && *token.FG != colors[slot-1] {
					t.Errorf("spaces[%d][%d]: palette %s", r, c, *token.FG)
				}
			}
		}
	}
	agents := targetRows([]string{"agent"}, "machine", "workspace", "tab")
	if agents[1][0].Name != "agent" || agents[0][9].Name != "machine" || agents[0][10].Name != "workspace" || agents[0][11].Name != "tab" {
		t.Errorf("agents tails: %+v", agents)
	}
}
