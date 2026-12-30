package setup

import (
	"strings"

	"github.com/pelletier/go-toml/v2"
	"github.com/pelletier/go-toml/v2/unstable"
)

// completeRows supplies only missing defaults; Preview still validates and
// marks every layout before any candidate can be written.
func completeRows(data []byte) ([]byte, error) {
	var root map[string]any
	if toml.Unmarshal(data, &root) != nil {
		return nil, ErrInvalidTOML
	}
	var edits []splice
	var appendTables strings.Builder
	raw := string(data)
	for _, name := range []string{"spaces", "agents"} {
		path := "ui.sidebar." + name
		table := root
		for _, key := range strings.Split(path, ".") {
			value, present := table[key]
			if !present {
				table = nil
				break
			}
			var ok bool
			if table, ok = value.(map[string]any); !ok {
				return nil, ErrInvalidTOML
			}
		}
		if _, present := table["rows"]; present {
			continue
		}
		offset, err := rowsInsertion(data, path)
		if err != nil {
			return nil, err
		}
		nl := "\n"
		if strings.Contains(raw, "\r\n") {
			nl = "\r\n"
		}
		var rows []string
		for _, row := range goldenStandardLayouts[path] {
			rows = append(rows, `["`+strings.Join(row, `", "`)+`"]`)
		}
		text := "rows = [" + strings.Join(rows, ", ") + "]" + nl
		if offset < 0 {
			appendTables.WriteString(nl + "[" + path + "]" + nl + text)
			continue
		} else if offset == len(data) && !strings.HasSuffix(raw, "\n") {
			text = nl + text
		}
		edits = append(edits, splice{offset, offset, text})
	}
	if appendTables.Len() != 0 {
		edits = append(edits, splice{len(data), len(data), appendTables.String()})
	}
	if len(edits) == 0 {
		return data, nil
	}
	out, err := applySplices(raw, edits)
	return []byte(out), err
}

// Use the pinned decoder's expression boundaries, not header-like text inside
// multiline strings. Reject assignments that construct the destination table.
func rowsInsertion(data []byte, path string) (int, error) {
	var p unstable.Parser
	p.Reset(data)
	offset, scope := -1, ""
	for p.NextExpression() {
		n := p.Expression()
		var keys []string
		end := 0
		for it := n.Key(); it.Next(); {
			key := it.Node()
			keys = append(keys, string(key.Data))
			end = int(key.Raw.Offset + key.Raw.Length)
		}
		key := strings.Join(keys, ".")
		switch n.Kind {
		case unstable.Table, unstable.ArrayTable:
			scope = key + "."
			if key == path && n.Kind == unstable.Table {
				offset = len(data)
				if i := strings.IndexByte(string(data[end:]), '\n'); i >= 0 {
					offset = end + i + 1
				}
			}
		case unstable.KeyValue:
			full := scope + key
			if len(keys) > 1 && strings.HasPrefix(path+".", scope+keys[0]+".") ||
				path == full || strings.HasPrefix(path, full+".") ||
				len(keys) > 1 && strings.HasPrefix(full, path+".") {
				return -1, ErrAmbiguousDoc
			}
		}
	}
	return offset, p.Error()
}
