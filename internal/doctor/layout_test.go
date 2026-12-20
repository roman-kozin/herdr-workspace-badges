package doctor

import (
	"reflect"
	"slices"
	"testing"
)

func example() Layout {
	row := []Token{{Name: "state_icon"}}
	for _, name := range markers {
		row = append(row, Token{Name: name})
	}
	return Layout{append(row, Token{Name: "workspace"}), {{Name: "branch"}, {Name: "git_status"}}}
}

func TestCheck(t *testing.T) {
	custom, invalid := "#aB3", "\x1b[31mPRIVATE"
	for _, tc := range []struct {
		name string
		edit func(*Input)
		want []Finding
	}{
		{name: "normative"},
		{name: "custom reordered and split", edit: func(in *Input) {
			row := in.ByAgent[0][0]
			slices.Reverse(row)
			row[1].FG = &custom
			in.ByAgent[0] = Layout{row[:4], row[4:]}
		}},
		{name: "missing only in override", edit: func(in *Input) { in.ByAgent[0][0] = in.ByAgent[0][0][2:] }, want: []Finding{
			{Layout: "ui.sidebar.agents.rows_by_agent", Key: "$wsb_01", Cause: "missing", Effect: "marker_not_displayed", Remedy: "add_marker", Override: 1},
		}},
		{name: "duplicate across rows", edit: func(in *Input) { in.ByAgent[0][1] = append(in.ByAgent[0][1], Token{Name: "$wsb_01"}) }, want: []Finding{
			{Layout: "ui.sidebar.agents.rows_by_agent", Key: "$wsb_01", Cause: "duplicate", Effect: "marker_repeated", Remedy: "keep_one_marker", Override: 1, Row: 2, Token: 2},
		}},
		{name: "unavailable is not missing markers", edit: func(in *Input) { in.ByAgent = nil }, want: []Finding{
			{Layout: "ui.sidebar.agents.rows_by_agent", Key: "rows_by_agent", Cause: "unavailable", Effect: "overrides_unchecked", Remedy: "supply_override_inventory"},
		}},
		{name: "fixed diagnostics for style and rule", edit: func(in *Input) {
			in.Spaces[0][0].RuleFG = []*string{nil}
			in.Spaces[0][1].FG = &invalid
			in.Spaces[0][2].RuleFG = []*string{&invalid}
		}, want: []Finding{
			{Layout: "ui.sidebar.spaces.rows", Key: "rules", Cause: "non_text_rules", Effect: "native_rejection", Remedy: "remove_rules_from_non_text_token", Row: 1, Token: 1},
			{Layout: "ui.sidebar.spaces.rows", Key: "fg", Cause: "invalid_fg", Effect: "native_rejection", Remedy: "use_rgb_hex", Row: 1, Token: 2},
			{Layout: "ui.sidebar.spaces.rows", Key: "fg", Cause: "invalid_fg", Effect: "native_rejection", Remedy: "use_rgb_hex", Row: 1, Token: 3, Rule: 1},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			makeInput := func() Input {
				agents := func() Layout {
					row := example()[0][:9]
					return Layout{append(row, Token{Name: "machine"}, Token{Name: "workspace"}, Token{Name: "tab"}), {{Name: "agent"}}}
				}
				in := Input{example(), agents(), []Layout{agents(), agents()}}
				if tc.edit != nil {
					tc.edit(&in)
				}
				return in
			}
			in := makeInput()
			for range 2 {
				if got := Check(in); !reflect.DeepEqual(got, tc.want) {
					t.Fatalf("got %#v, want %#v", got, tc.want)
				}
				if !reflect.DeepEqual(in, makeInput()) {
					t.Fatal("input mutated")
				}
			}
		})
	}
}

func TestLimits(t *testing.T) {
	for _, n := range []int{16, 17} {
		spaces := make(Layout, n)
		spaces[0] = make([]Token, n)
		copy(spaces[0], example()[0])
		spaces[0][1].RuleFG = make([]*string, n)
		got := Check(Input{spaces, example(), []Layout{}})
		var causes []string
		for _, issue := range got {
			causes = append(causes, issue.Cause)
		}
		var want []string
		if n == 17 {
			want = []string{"row_limit", "token_limit", "rule_limit"}
		}
		if !slices.Equal(causes, want) {
			t.Errorf("limit %d: %v, want %v", n, causes, want)
		}
	}
}
