// Package doctor checks a supplied sidebar projection, not TOML or live state.
package doctor

// Input contains the two base layouts and each agent replacement in source
// order. A nil Layout means unavailable; an empty non-nil Layout is checked.
// A nil ByAgent means the override inventory is unavailable, not known empty.
type Input struct {
	Spaces, Agents Layout
	ByAgent        []Layout
}

type Layout [][]Token

// Token is a projection of already decoded fields, before native validation.
// Nil FG means the field is absent. RuleFG has one entry per rule in source
// order, including nil entries for rules without fg.
type Token struct {
	Name   string
	FG     *string
	RuleFG []*string
}

// Finding contains only fixed keys and diagnostics. Override is a one-based
// ordinal into ByAgent, never an untrusted agent name. Zero coordinates mean
// not applicable; other coordinates are one-based.
// Cause, Effect and Remedy are semantic codes, not user-facing text.
type Finding struct {
	Layout, Key, Cause, Effect, Remedy string
	Override, Row, Token, Rule         int
}

var markers = [...]string{"$wsb_01", "$wsb_02", "$wsb_03", "$wsb_04", "$wsb_05", "$wsb_06", "$wsb_07", "$wsb_08"}

// Check reports only checks implemented for this projection; no findings does
// not establish native validity or that a live server uses these layouts.
func Check(input Input) []Finding {
	var findings []Finding
	check := func(layout Layout, path string, override int) {
		add := func(key, cause, effect, remedy string, row, token, rule int) {
			findings = append(findings, Finding{path, key, cause, effect, remedy, override, row, token, rule})
		}
		if layout == nil {
			add("rows", "missing_rows", "layout_unchecked", "supply_layout", 0, 0, 0)
			return
		}
		if len(layout) > 16 {
			add("rows", "row_limit", "native_rejection", "reduce_rows", 0, 0, 0)
		}
		var seen [len(markers)]bool
		for r, row := range layout {
			if len(row) > 16 {
				add("rows", "token_limit", "native_rejection", "reduce_tokens", r+1, 0, 0)
			}
			for t, token := range row {
				for i, marker := range markers {
					if token.Name == marker {
						if seen[i] {
							add(marker, "duplicate", "marker_repeated", "keep_one_marker", r+1, t+1, 0)
						}
						seen[i] = true
						break
					}
				}
				if len(token.RuleFG) > 16 {
					add("rules", "rule_limit", "native_rejection", "reduce_rules", r+1, t+1, 0)
				}
				if len(token.RuleFG) > 0 && (token.Name == "state_icon" || token.Name == "git_status") {
					add("rules", "non_text_rules", "native_rejection", "remove_rules_from_non_text_token", r+1, t+1, 0)
				}
				if !validFG(token.FG) {
					add("fg", "invalid_fg", "native_rejection", "use_rgb_hex", r+1, t+1, 0)
				}
				for n, fg := range token.RuleFG {
					if !validFG(fg) {
						add("fg", "invalid_fg", "native_rejection", "use_rgb_hex", r+1, t+1, n+1)
					}
				}
			}
		}
		for i, marker := range markers {
			if !seen[i] {
				add(marker, "missing", "marker_not_displayed", "add_marker", 0, 0, 0)
			}
		}
	}
	check(input.Spaces, "ui.sidebar.spaces.rows", 0)
	check(input.Agents, "ui.sidebar.agents.rows", 0)
	const overrides = "ui.sidebar.agents.rows_by_agent"
	if input.ByAgent == nil {
		findings = append(findings, Finding{Layout: overrides, Key: "rows_by_agent", Cause: "unavailable", Effect: "overrides_unchecked", Remedy: "supply_override_inventory"})
	}
	for i, layout := range input.ByAgent {
		check(layout, overrides, i+1)
	}
	return findings
}

func validFG(fg *string) bool {
	if fg == nil {
		return true
	}
	s := *fg
	if (len(s) != 4 && len(s) != 7) || s[0] != '#' {
		return false
	}
	for _, c := range s[1:] {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}
