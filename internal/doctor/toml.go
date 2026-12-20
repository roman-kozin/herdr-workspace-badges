package doctor

import (
	"maps"
	"slices"

	"github.com/pelletier/go-toml/v2"
)

// CheckTOML checks only the supplied file's explicit sidebar configuration.
// Overrides use one-based ordinals in sorted, case-sensitive decoded key order;
// neither those keys nor decoder errors are returned. Syntax or projection
// errors prevent checking a partial projection.
func CheckTOML(data []byte) []Finding {
	var root map[string]any
	if err := toml.Unmarshal(data, &root); err != nil {
		return []Finding{{Key: "toml", Cause: "invalid_toml", Effect: "layout_unchecked", Remedy: "fix_toml_syntax"}}
	}
	bad := func(path, key string, ordinal int) []Finding {
		return []Finding{{Layout: path, Key: key, Override: ordinal, Cause: "invalid_shape", Effect: "layout_unchecked", Remedy: "fix_sidebar_structure"}}
	}
	ui, ok := table(root, "ui")
	if !ok {
		return bad("ui", "ui", 0)
	}
	sidebar, ok := table(ui, "sidebar")
	if !ok {
		return bad("ui.sidebar", "sidebar", 0)
	}
	var in Input
	read := func(section string, dest *Layout) []Finding {
		path := "ui.sidebar." + section
		fields, ok := table(sidebar, section)
		if !ok {
			return bad(path, section, 0)
		}
		if value, present := fields["rows"]; present {
			rows, ok := decodeRows(value)
			if !ok {
				return bad(path+".rows", "rows", 0)
			}
			*dest = rows
		}
		return nil
	}
	if issues := read("spaces", &in.Spaces); issues != nil {
		return issues
	}
	if issues := read("agents", &in.Agents); issues != nil {
		return issues
	}
	agents, _ := table(sidebar, "agents") // read above already checked it.
	const path = "ui.sidebar.agents.rows_by_agent"
	overrides, ok := table(agents, "rows_by_agent")
	if !ok {
		return bad(path, "rows_by_agent", 0)
	}
	keys := slices.Sorted(maps.Keys(overrides))
	in.ByAgent = make([]Layout, 0, len(keys))
	for i, key := range keys {
		rows, ok := decodeRows(overrides[key])
		if !ok {
			return bad(path, "rows", i+1)
		}
		in.ByAgent = append(in.ByAgent, rows)
	}
	return Check(in)
}

func table(parent map[string]any, key string) (map[string]any, bool) {
	value, present := parent[key]
	if !present {
		return nil, true
	}
	fields, ok := value.(map[string]any)
	return fields, ok
}

func decodeRows(value any) (Layout, bool) {
	rows, ok := value.([]any)
	if !ok {
		return nil, false
	}
	layout := make(Layout, len(rows))
	for i, value := range rows {
		row, ok := value.([]any)
		if !ok {
			return nil, false
		}
		layout[i] = make([]Token, len(row))
		for j, value := range row {
			token, ok := decodeToken(value)
			if !ok {
				return nil, false
			}
			layout[i][j] = token
		}
	}
	return layout, true
}

func decodeToken(value any) (Token, bool) {
	if name, ok := value.(string); ok {
		return Token{Name: name}, true
	}
	fields, ok := value.(map[string]any)
	if !ok {
		return Token{}, false
	}
	name, ok := fields["token"].(string)
	if !ok {
		return Token{}, false
	}
	fg, ok := decodeFG(fields)
	if !ok {
		return Token{}, false
	}
	token := Token{Name: name, FG: fg}
	if value, present := fields["rules"]; present {
		rules, ok := value.([]any)
		if !ok {
			return Token{}, false
		}
		token.RuleFG = make([]*string, len(rules))
		for i, rule := range rules {
			fields, ok := rule.(map[string]any)
			if !ok {
				return Token{}, false
			}
			fg, ok := decodeFG(fields)
			if !ok {
				return Token{}, false
			}
			token.RuleFG[i] = fg
		}
	}
	return token, true
}

func decodeFG(fields map[string]any) (*string, bool) {
	value, present := fields["fg"]
	if !present {
		return nil, true
	}
	fg, ok := value.(string)
	return &fg, ok
}
