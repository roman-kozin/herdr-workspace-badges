// Package setup projects a supplied TOML file onto the standard badge
// layouts. It performs no I/O: callers own every write, lock and rollback.
package setup

import (
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/pelletier/go-toml/v2"
	"github.com/roman-kozin/herdr-workspace-badges/internal/doctor"
)

// Refusals are fixed sentinels so callers can classify failures without
// parsing text.
var (
	ErrInvalidTOML = errors.New("invalid TOML; manual repair required")
	ErrOverLimit   = errors.New("layout exceeds native limits; manual repair required")
)

// Palette follows the approved specification: index i uses markers[i] and
// colors[i%8], shapes are fixed per slot range.
var colors = [8]string{"#4D9FFF", "#43D17A", "#FF8C32", "#AE7AFF", "#FFD43B", "#FF62C0", "#20D9E5", "#FF5252"}

func markerTokens() []doctor.Token {
	out := make([]doctor.Token, 0, 8)
	for i := range colors {
		fg := colors[i]
		out = append(out, doctor.Token{Name: fmt.Sprintf("$wsb_%02d", i+1), FG: &fg})
	}
	return out
}

// targetRows builds the standard composition: state_icon, every marker exactly
// once, the layout-specific trailing elements, then the approved second row
// (["branch", "git_status"] for Spaces, ["agent"] for Agents).
func targetRows(second []string, trailing ...string) [][]doctor.Token {
	row := append([]doctor.Token{{Name: "state_icon"}}, markerTokens()...)
	row = append(row, tokens(trailing)...)
	return [][]doctor.Token{row, tokens(second)}
}

func tokens(names []string) []doctor.Token {
	out := make([]doctor.Token, 0, len(names))
	for _, name := range names {
		out = append(out, doctor.Token{Name: name})
	}
	return out
}

// SectionPlan describes one base layout or agent override. Current holds the
// decoded source projection in source order; Target is always the standard
// layout. Changed() == false means Keep: the section already matches.
type SectionPlan struct {
	Path     string
	Override int
	Current  [][]doctor.Token
	Target   [][]doctor.Token
}

// Changed reports whether applying Target would alter Current.
func (s SectionPlan) Changed() bool { return !equal(s.Current, s.Target) }

// Plan decodes ui.sidebar rows and compares each projection with the standard.
// Malformed TOML or a projection outside the native row/token limits is a
// refusal, never a partial plan. Keys outside the projection are untouched.
func Plan(data []byte) ([]SectionPlan, error) {
	var root map[string]any
	if err := toml.Unmarshal(data, &root); err != nil {
		return nil, ErrInvalidTOML
	}
	ui, ok := table(root, "ui")
	if !ok {
		return nil, ErrInvalidTOML
	}
	sidebar, ok := table(ui, "sidebar")
	if !ok {
		return nil, ErrInvalidTOML
	}
	var out []SectionPlan
	base := func(section string, target [][]doctor.Token) error {
		fields, ok := table(sidebar, section)
		if !ok {
			return ErrInvalidTOML
		}
		value, present := fields["rows"]
		if !present {
			value = []any{}
		}
		current, ok := decodeRows(value)
		if !ok {
			return ErrInvalidTOML
		}
		if err := checkLimits(current); err != nil {
			return err
		}
		out = append(out, SectionPlan{"ui.sidebar." + section, 0, current, target})
		return nil
	}
	if err := base("spaces", targetRows([]string{"branch", "git_status"}, "workspace")); err != nil {
		return nil, err
	}
	agents, ok := table(sidebar, "agents")
	if !ok {
		return nil, ErrInvalidTOML
	}
	if err := base("agents", targetRows([]string{"agent"}, "machine", "workspace", "tab")); err != nil {
		return nil, err
	}
	// Absent overrides mean no replacement layouts; a present non-table is
	// invalid input, not an empty inventory.
	var overrides map[string]any
	if raw, present := agents["rows_by_agent"]; present {
		typed, ok := raw.(map[string]any)
		if !ok {
			return nil, ErrInvalidTOML
		}
		overrides = typed
	}
	keys := slices.Sorted(maps.Keys(overrides))
	for i, key := range keys {
		value, ok := overrides[key]
		if !ok {
			return nil, ErrInvalidTOML
		}
		current, ok := decodeRows(value)
		if !ok {
			return nil, ErrInvalidTOML
		}
		if err := checkLimits(current); err != nil {
			return nil, err
		}
		out = append(out, SectionPlan{"ui.sidebar.agents.rows_by_agent", i + 1, current, targetRows([]string{"agent"}, "machine", "workspace", "tab")})
	}
	return out, nil
}

func checkLimits(rows [][]doctor.Token) error {
	if len(rows) > 16 {
		return ErrOverLimit
	}
	for _, row := range rows {
		if len(row) > 16 {
			return ErrOverLimit
		}
		for _, token := range row {
			if len(token.RuleFG) > 16 {
				return ErrOverLimit
			}
		}
	}
	return nil
}

func table(value map[string]any, key string) (map[string]any, bool) {
	table, ok := value[key].(map[string]any)
	return table, ok
}

func decodeRows(value any) ([][]doctor.Token, bool) {
	rows, ok := value.([]any)
	if !ok {
		return nil, false
	}
	out := make([][]doctor.Token, 0, len(rows))
	for _, item := range rows {
		row, ok := item.([]any)
		if !ok {
			return nil, false
		}
		tokens := make([]doctor.Token, 0, len(row))
		for _, element := range row {
			switch typed := element.(type) {
			case string:
				tokens = append(tokens, doctor.Token{Name: typed})
			case map[string]any:
				token, ok := decodeStyled(typed)
				if !ok {
					return nil, false
				}
				tokens = append(tokens, token)
			default:
				return nil, false
			}
		}
		out = append(out, tokens)
	}
	return out, true
}

func decodeStyled(value map[string]any) (doctor.Token, bool) {
	name, ok := value["token"].(string)
	if !ok {
		return doctor.Token{}, false
	}
	token := doctor.Token{Name: name}
	if fg, present := value["fg"]; present {
		text, ok := fg.(string)
		if !ok {
			return doctor.Token{}, false
		}
		token.FG = &text
	}
	if rules, present := value["rules"]; present {
		list, ok := rules.([]any)
		if !ok {
			return doctor.Token{}, false
		}
		token.RuleFG = make([]*string, 0, len(list))
		for _, rule := range list {
			body, ok := rule.(map[string]any)
			if !ok {
				return doctor.Token{}, false
			}
			fg, present := body["fg"]
			if !present {
				token.RuleFG = append(token.RuleFG, nil)
				continue
			}
			text, ok := fg.(string)
			if !ok {
				return doctor.Token{}, false
			}
			token.RuleFG = append(token.RuleFG, &text)
		}
	}
	return token, true
}

func equal(a, b [][]doctor.Token) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if len(a[i]) != len(b[i]) {
			return false
		}
		for j := range a[i] {
			x, y := a[i][j], b[i][j]
			if x.Name != y.Name || (x.FG == nil) != (y.FG == nil) || x.FG != nil && *x.FG != *y.FG ||
				len(x.RuleFG) != len(y.RuleFG) {
				return false
			}
			for k := range x.RuleFG {
				if (x.RuleFG[k] == nil) != (y.RuleFG[k] == nil) || x.RuleFG[k] != nil && *x.RuleFG[k] != *y.RuleFG[k] {
					return false
				}
			}
		}
	}
	return true
}
