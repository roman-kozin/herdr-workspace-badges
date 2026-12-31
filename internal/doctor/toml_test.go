package doctor

import (
	"bytes"
	"reflect"
	"strings"
	"testing"
)

const markerRow = `['$wsb_01', '$wsb_02', '$wsb_03', '$wsb_04', '$wsb_05', '$wsb_06', '$wsb_07', '$wsb_08']`
const normativeTOML = `
[ui.sidebar.spaces]
rows = [["state_icon", {token="$wsb_01", fg="#4D9FFF"}, "$wsb_02", "$wsb_03", "$wsb_04", "$wsb_05", "$wsb_06", "$wsb_07", "$wsb_08", "workspace"], ["branch", "git_status"]]
[ui.sidebar.agents]
rows = [["state_icon", "$wsb_01", "$wsb_02", "$wsb_03", "$wsb_04", "$wsb_05", "$wsb_06", "$wsb_07", "$wsb_08", "machine", "workspace", "tab"], ["agent"]]
`

func TestCheckTOML(t *testing.T) {
	const over = "ui.sidebar.agents.rows_by_agent"
	for _, tc := range []struct {
		name, text string
		causes     []string
	}{
		{"normative", normativeTOML, nil},
		{"absent overrides", normativeTOML + "\n[unrelated]\nrows = 12", nil},
		{"empty override table", normativeTOML + "\n[" + over + "]", nil},
		{"custom ordered independently", normativeTOML + `
[ui.sidebar.agents.rows_by_agent]
claude = [[{token="$wsb_08", fg="#aBc"}, "$wsb_07"], ["$wsb_06", "$wsb_05", "$wsb_04", "$wsb_03", "$wsb_02", "$wsb_01"]]
`, nil},
		{"override missing and duplicate", normativeTOML + "\n[" + over + "]\ncodex = [" + markerRow + `, ["$wsb_01"]]
claude = [["$wsb_02", "$wsb_03", "$wsb_04", "$wsb_05", "$wsb_06", "$wsb_07", "$wsb_08"]]`, []string{"missing", "duplicate"}},
		{"case sensitive table", strings.Replace(normativeTOML, "sidebar.spaces", "sidebar.Spaces", 1), []string{"missing_rows"}},
		{"case sensitive key", strings.Replace(normativeTOML, "rows =", "Rows =", 1), []string{"missing_rows"}},
		{"case sensitive token", strings.Replace(normativeTOML, "$wsb_01", "$WSB_01", 1), []string{"missing"}},
		{"case sensitive inline token key", strings.Replace(normativeTOML, "{token=", "{Token=", 1), []string{"invalid_shape"}},
		{"absent section", "", []string{"missing_rows", "missing_rows"}},
		{"absent rows", "[ui.sidebar.spaces]\n[ui.sidebar.agents]", []string{"missing_rows", "missing_rows"}},
		{"empty rows", "[ui.sidebar.spaces]\nrows=[]\n[ui.sidebar.agents]\nrows=[" + markerRow + "]", []string{"missing", "missing", "missing", "missing", "missing", "missing", "missing", "missing"}},
		{"invalid section", "[ui]\nsidebar = []", []string{"invalid_shape"}},
		{"invalid rows", "[ui.sidebar.spaces]\nrows = {}", []string{"invalid_shape"}},
		{"invalid row", "[ui.sidebar.spaces]\nrows = [false]", []string{"invalid_shape"}},
		{"invalid override", normativeTOML + "\n[" + over + "]\nPRIVATE = true", []string{"invalid_shape"}},
		{"invalid token", strings.Replace(normativeTOML, `"state_icon"`, `42`, 1), []string{"invalid_shape"}},
		{"invalid fg type", strings.Replace(normativeTOML, `fg="#4D9FFF"`, `fg=42`, 1), []string{"invalid_shape"}},
		{"invalid rules type", strings.Replace(normativeTOML, `fg="#4D9FFF"`, `rules=false`, 1), []string{"invalid_shape"}},
		{"invalid rule type", strings.Replace(normativeTOML, `fg="#4D9FFF"`, `rules=[false]`, 1), []string{"invalid_shape"}},
		{"invalid rule fg", strings.Replace(normativeTOML, `fg="#4D9FFF"`, `rules=[{equals="■", fg="PRIVATE"}]`, 1), []string{"invalid_fg"}},
		{"syntax not exposed", `[PRIVATE`, []string{"invalid_toml"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := []byte(tc.text)
			findings := CheckTOML(data)
			var got []string
			for _, f := range findings {
				got = append(got, f.Cause)
				if strings.Contains(f.Layout+f.Key+f.Cause+f.Effect+f.Remedy, "PRIVATE") {
					t.Fatal("raw input leaked")
				}
			}
			if !reflect.DeepEqual(got, tc.causes) || !bytes.Equal(data, []byte(tc.text)) {
				t.Fatalf("findings=%+v, want causes=%v and unchanged bytes", findings, tc.causes)
			}
			if tc.name == "override missing and duplicate" && (findings[0].Override != 1 || findings[0].Key != "$wsb_01" || findings[1].Override != 2) {
				t.Fatalf("wrong override mapping: %+v", findings)
			}
		})
	}
}

func TestTOMLLimits(t *testing.T) {
	for _, n := range []int{16, 17} {
		row := strings.TrimSuffix(markerRow, "]") + strings.Repeat(`, "workspace"`, n-9) + `, {token="agent", rules=[` +
			strings.Repeat(`{equals="ready"},`, n) + `]}]`
		text := "[ui.sidebar.spaces]\nrows=[" + markerRow + "]\n[ui.sidebar.agents]\nrows=[" + row + strings.Repeat(", []", n-1) + "]"
		got := CheckTOML([]byte(text))
		var want []string
		if n == 17 {
			want = []string{"row_limit", "token_limit", "rule_limit"}
		}
		var causes []string
		for _, f := range got {
			causes = append(causes, f.Cause)
		}
		if !reflect.DeepEqual(causes, want) {
			t.Fatalf("limit %d: %+v, want %v", n, got, want)
		}
	}
}
