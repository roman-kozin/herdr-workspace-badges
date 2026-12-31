package setup

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

// colors follows docs/SPECIFICATION.md slots 1..8.
var colors = [8]string{"#4D9FFF", "#43D17A", "#FF8C32", "#AE7AFF", "#FFD43B", "#FF62C0", "#20D9E5", "#FF5252"}

func markerColor(name string) (string, bool) {
	for i := range colors {
		if name == fmt.Sprintf("$wsb_%02d", i+1) {
			return colors[i], true
		}
	}
	return "", false
}

type splice struct {
	start, end int
	text       string
}

// Mode separates the two approved commands: Setup adds missing markers only
// into a proven standard unmarked layout and never restyles existing custom
// layouts; Resetup restores standard styling and placement after the unique
// state_icon while preserving every other element's bytes and order.
type Mode int

const (
	ModeSetup Mode = iota
	ModeResetup
)

// goldenStandardLayouts is the proven default composition from the pinned
// Herdr v0.9.5 sources (src/config/sidebar.rs Default impls, mirrored by the
// commented defaults in src/main.rs:355,366 at commit 2ecf19a9).
var goldenStandardLayouts = map[string][][]string{
	"ui.sidebar.spaces": {{"state_icon", "workspace"}, {"branch", "git_status"}},
	"ui.sidebar.agents": {{"state_icon", "machine", "workspace", "tab"}, {"agent"}},
}

// Preview renders the marker-only candidate and one structural line per
// section. Every other token, comment, key and section keeps its bytes.
// Ambiguous shapes, non-golden unmarked layouts and override keys without a
// proven template are refused for manual repair rather than guessed.
func Preview(original []byte, mode Mode) (candidate []byte, lines []string, err error) {
	if len(original) > configLimit {
		return nil, nil, ErrConfigSize
	}
	if mode == ModeSetup {
		var err error
		original, err = completeRows(original)
		if err != nil {
			return nil, nil, err
		}
	}
	doc, err := parseDocument(original)
	if err != nil {
		return nil, nil, err
	}
	type sectionPreview struct {
		action, label, before string
		count, edits          int
	}
	var plans []sectionPreview
	var edits []splice
	for _, section := range doc.sections {
		before, err := markerLayout(doc.raw, section)
		if err != nil {
			return nil, nil, err
		}
		action, count, sectionEdits, err := planSection(doc.raw, section, mode)
		if err != nil {
			return nil, nil, err
		}
		label := section.path
		if section.override > 0 {
			label = fmt.Sprintf("ui.sidebar.agents.rows_by_agent #%d", section.override)
		}
		plans = append(plans, sectionPreview{action, label, before, count, len(sectionEdits)})
		edits = append(edits, sectionEdits...)
	}
	out, err := applySplices(doc.raw, edits)
	if err != nil {
		return nil, nil, err
	}
	if len(out) > configLimit {
		return nil, nil, ErrConfigSize
	}
	after, err := parseDocument([]byte(out))
	if err != nil || len(after.sections) != len(plans) {
		return nil, nil, ErrAmbiguousDoc
	}
	for i, plan := range plans {
		layout, err := markerLayout(after.raw, after.sections[i])
		if err != nil {
			return nil, nil, err
		}
		lines = append(lines, fmt.Sprintf("%s %s markers=%d edits=%d before=%s after=%s", plan.action, plan.label, plan.count, plan.edits, plan.before, layout))
	}
	return []byte(out), lines, nil
}

// markerBlock is the canonical eight-token composition inserted as one unit.
func markerBlock() string {
	tokens := make([]string, 0, 8)
	for i := range colors {
		tokens = append(tokens, fmt.Sprintf(`{ token = "$wsb_%02d", fg = "%s" }`, i+1, colors[i]))
	}
	return strings.Join(tokens, ", ")
}

const baseCount = 2 // ui.sidebar.spaces and ui.sidebar.agents always precede overrides

func sortOverrideSections(doc *document) {
	overrides := doc.sections[baseCount:]
	slices.SortStableFunc(overrides, func(a, b docSection) int {
		ka := strings.TrimPrefix(a.path, "ui.sidebar.agents.rows_by_agent.")
		kb := strings.TrimPrefix(b.path, "ui.sidebar.agents.rows_by_agent.")
		return strings.Compare(ka, kb)
	})
	for i, section := range overrides {
		section.override = i + 1
		doc.sections[baseCount+i] = section
	}
}

func applySplices(raw string, edits []splice) (string, error) {
	slices.SortStableFunc(edits, func(a, b splice) int {
		if a.start == b.start {
			return a.end - b.end // insert before deleting a comma at the same offset
		}
		return a.start - b.start
	})
	var out strings.Builder
	pos := 0
	for _, e := range edits {
		if e.start < pos || e.end < e.start || e.end > len(raw) {
			return "", ErrAmbiguousDoc
		}
		out.WriteString(raw[pos:e.start])
		out.WriteString(e.text)
		pos = e.end
	}
	out.WriteString(raw[pos:])
	return out.String(), nil
}

type docSection struct {
	path     string
	override int
	header   int // line index addressing the rows value (or override key line)
}

type document struct {
	raw      string
	lines    []docLine
	sections []docSection
}

func parseDocument(original []byte) (*document, error) {
	if err := validateShape(original); err != nil {
		return nil, err
	}
	lines := splitLines(string(original))
	doc := &document{raw: string(original), lines: lines}
	base := func(path string) (docSection, error) {
		hits := indices(lines, "["+path+"]")
		if len(hits) != 1 {
			return docSection{}, ErrAmbiguousDoc
		}
		line, found := findAssignment(lines, hits[0]+1, scopeEnd(lines, hits[0]), "rows")
		if !found {
			return docSection{}, ErrAmbiguousDoc // inserting rows would choose a position
		}
		return docSection{path: path, header: line}, nil
	}
	spaces, err := base("ui.sidebar.spaces")
	if err != nil {
		return nil, err
	}
	doc.sections = append(doc.sections, spaces)
	agents, err := base("ui.sidebar.agents")
	if err != nil {
		return nil, err
	}
	doc.sections = append(doc.sections, agents)
	headers := indices(lines, "[ui.sidebar.agents.rows_by_agent]")
	if len(headers) == 0 {
		return doc, nil // absent overrides mean no replacement layouts
	}
	if len(headers) != 1 {
		return nil, ErrAmbiguousDoc
	}
	header := headers[0]
	end := scopeEnd(lines, header)
	for i := header + 1; i < end; i++ {
		key, ok := assignmentKey(lines[i].text)
		if !ok {
			continue
		}
		doc.sections = append(doc.sections, docSection{path: "ui.sidebar.agents.rows_by_agent." + key, override: len(doc.sections) - baseCount + 1, header: i})
	}
	// Ordinals follow sorted, case-sensitive key order like Plan decoding.
	sortOverrideSections(doc)
	return doc, nil
}

type plannedToken struct {
	start, end int
	marker     bool
}

type sectionScan struct {
	rows   [][2]int
	tokens [][]plannedToken
	names  [][]string
}

func scanSection(raw string, section docSection) (sectionScan, error) {
	lines := splitLines(raw)
	if section.header < 0 || section.header >= len(lines) {
		return sectionScan{}, ErrAmbiguousDoc
	}
	line := lines[section.header]
	eq := strings.Index(line.text, "=")
	if eq < 0 {
		return sectionScan{}, ErrAmbiguousDoc
	}
	pos := line.start + eq + 1
	for pos < line.start+len(line.text) && (raw[pos] == ' ' || raw[pos] == '\t') {
		pos++
	}
	valueEnd, ok := valueSpan(raw, pos)
	if !ok {
		return sectionScan{}, ErrAmbiguousDoc
	}
	scan := sectionScan{rows: innerArraySpans(raw, pos, valueEnd)}
	for _, row := range scan.rows {
		var rowTokens []plannedToken
		var names []string
		for _, tok := range tokenSpans(raw, row[0], row[1]) {
			name := tokenLabel(raw[tok[0]:tok[1]])
			_, isMarker := markerColor(name)
			rowTokens = append(rowTokens, plannedToken{tok[0], tok[1], isMarker})
			names = append(names, name)
		}
		scan.tokens = append(scan.tokens, rowTokens)
		scan.names = append(scan.names, names)
	}
	return scan, nil
}

// markerLayout is the disclosure-safe structural diff: only canonical marker
// names and their 1-based row/token positions, never arbitrary TOML values.
func markerLayout(raw string, section docSection) (string, error) {
	scan, err := scanSection(raw, section)
	if err != nil {
		return "", err
	}
	var markers []string
	for i, row := range scan.tokens {
		for j, token := range row {
			if token.marker {
				markers = append(markers, fmt.Sprintf("%s@r%d:t%d", scan.names[i][j], i+1, j+1))
			}
		}
	}
	if len(markers) == 0 {
		return "none", nil
	}
	return strings.Join(markers, ","), nil
}

// planSection locates one rows value and plans the mode-specific marker
// edit. Token spans keep original text so untouched elements stay verbatim.
func planSection(raw string, section docSection, mode Mode) (string, int, []splice, error) {
	scan, err := scanSection(raw, section)
	if err != nil {
		return "", 0, nil, err
	}
	rows, tokens, rowNames := scan.rows, scan.tokens, scan.names
	var icons, markers []plannedToken
	for i, row := range tokens {
		for j, token := range row {
			switch {
			case rowNames[i][j] == "state_icon":
				icons = append(icons, token)
			case token.marker:
				markers = append(markers, token)
			}
		}
	}
	block := ", " + markerBlock()
	switch mode {
	case ModeSetup:
		if len(markers) > 0 {
			// An existing custom layout, even when styled differently, is kept.
			return "KEEP", len(markers), nil, nil
		}
		if len(icons) != 1 || !matchesGolden(section, rowNames) {
			return "", 0, nil, ErrAmbiguousDoc
		}
		icon := icons[0]
		return "INSERT", 0, []splice{{icon.end, icon.end, block}}, nil
	case ModeResetup:
		if len(icons) != 1 {
			return "", 0, nil, ErrAmbiguousDoc
		}
		icon := icons[0]
		if alreadyCanonical(raw, icon, markers) {
			return "KEEP", len(markers), nil, nil
		}
		var edits []splice
		for i, row := range tokens {
			var err error
			edits, err = dropMarkers(raw, rows[i][1], row, edits)
			if err != nil {
				return "", 0, nil, err
			}
		}
		edits = append(edits, splice{icon.end, icon.end, block})
		return "RESTYLE", len(markers), edits, nil
	}
	return "", 0, nil, ErrAmbiguousDoc
}

func matchesGolden(section docSection, rows [][]string) bool {
	golden, ok := goldenStandardLayouts[section.path]
	if !ok || section.override > 0 {
		return false // override keys have no proven template in the sources
	}
	if len(rows) != len(golden) {
		return false
	}
	for i := range golden {
		if len(rows[i]) != len(golden[i]) {
			return false
		}
		for j := range golden[i] {
			if rows[i][j] != golden[i][j] {
				return false
			}
		}
	}
	return true
}

// alreadyCanonical reports whether every marker already sits immediately
// after state_icon in exact canonical order and styling.
func alreadyCanonical(raw string, icon plannedToken, markers []plannedToken) bool {
	if len(markers) != 8 {
		return false
	}
	canonical := canonicalMarkerTokens()
	pos := icon.end
	for i, marker := range markers {
		if !strings.HasPrefix(raw[pos:], ", ") {
			return false
		}
		pos += 2
		if marker.start != pos || raw[marker.start:marker.end] != canonical[i] {
			return false
		}
		pos = marker.end
	}
	return true
}

func canonicalMarkerTokens() []string {
	tokens := make([]string, 0, 8)
	for i := range colors {
		tokens = append(tokens, fmt.Sprintf(`{ token = "$wsb_%02d", fg = "%s" }`, i+1, colors[i]))
	}
	return tokens
}

// Leading markers own their following comma; after the first kept token,
// markers own their preceding comma. Remove only marker bytes and commas.
func dropMarkers(raw string, rowEnd int, tokens []plannedToken, edits []splice) ([]splice, error) {
	kept := false
	for i, tok := range tokens {
		if !tok.marker {
			kept = true
			continue
		}
		start, end := tok.end, rowEnd
		if kept {
			start, end = tokens[i-1].end, tok.start
		} else if i+1 < len(tokens) {
			end = tokens[i+1].start
		}
		gap := raw[start:end]
		if strings.TrimSpace(gap) == "," {
			comma := start + strings.IndexByte(gap, ',')
			edits = append(edits, splice{comma, comma + 1, ""})
		} else if kept || i+1 < len(tokens) || strings.TrimSpace(gap) != "" {
			return nil, ErrAmbiguousDoc
		}
		edits = append(edits, splice{tok.start, tok.end, ""})
	}
	return edits, nil
}

// tokenLabel extracts a token's semantic name from bare or styled text.
func tokenLabel(token string) string {
	token = strings.TrimSpace(token)
	if strings.HasPrefix(token, "{") {
		if value, ok := stringValue(token, "token"); ok {
			return value
		}
		return ""
	}
	if len(token) >= 2 {
		if q := token[0]; q == '"' || q == '\'' {
			if name, err := strconv.Unquote(token); err == nil {
				return name
			}
			return strings.Trim(token, string(q))
		}
	}
	return token
}

// innerArraySpans returns the [start,end) spans of top-level array elements
// that are themselves arrays (the rows), skipping strings and comments-free
// structure guaranteed by valueSpan.
func innerArraySpans(raw string, start, end int) [][2]int {
	var out [][2]int
	depth, inString, escaped, elemStart := 0, byte(0), false, -1
	for pos := start; pos < end; pos++ {
		ch := raw[pos]
		switch {
		case inString != 0:
			switch {
			case escaped:
				escaped = false
			case ch == '\\' && inString == '"':
				escaped = true
			case ch == inString:
				inString = 0
			}
		case ch == '"' || ch == '\'':
			if depth > 0 {
				inString = ch
			}
		case ch == '[':
			if depth == 1 {
				elemStart = pos
			}
			depth++
		case ch == ']':
			depth--
			if depth == 1 && elemStart >= 0 {
				out = append(out, [2]int{elemStart + 1, pos})
				elemStart = -1
			}
		case ch == ',' && depth == 0:
			// Stray top-level comma: malformed for rows; ignore safely.
		}
	}
	return out
}

// tokenSpans splits one row array's interior into top-level token spans.
// Strings at depth 0 are whole tokens; strings inside tables stay internal.
func tokenSpans(raw string, start, end int) [][2]int {
	var out [][2]int
	depth, inString, escaped, tokStart := 0, byte(0), false, -1
	for pos := start; pos <= end; pos++ {
		atEnd := pos == end
		var ch byte
		if !atEnd {
			ch = raw[pos]
		}
		switch {
		case inString != 0:
			if atEnd {
				continue
			}
			switch {
			case escaped:
				escaped = false
			case ch == '\\' && inString == '"':
				escaped = true
			case ch == inString:
				inString = 0
				if depth == 0 && tokStart >= 0 {
					out = append(out, [2]int{tokStart, pos + 1})
					tokStart = -1
				}
			}
		case atEnd:
			if tokStart >= 0 && depth == 0 {
				out = append(out, [2]int{tokStart, pos})
				tokStart = -1
			}
		case ch == '"' || ch == '\'':
			if depth == 0 {
				tokStart = pos
			}
			inString = ch
		case ch == '{' || ch == '[':
			if depth == 0 {
				tokStart = pos
			}
			depth++
		case ch == '}' || ch == ']':
			depth--
			if depth == 0 && tokStart >= 0 {
				out = append(out, [2]int{tokStart, pos + 1})
				tokStart = -1
			}
		case ch == ',' && depth == 0 && tokStart >= 0:
			out = append(out, [2]int{tokStart, pos})
			tokStart = -1
		}
	}
	return out
}

// stringValue extracts a quoted field value such as token = "..." or
// token = '...' from an inline table body, honouring nesting.
func stringValue(table, key string) (string, bool) {
	depth := 0
	inString := byte(0)
	escaped := false
	for i := 0; i < len(table); i++ {
		ch := table[i]
		if inString != 0 {
			switch {
			case escaped:
				escaped = false
			case ch == '\\' && inString == '"':
				escaped = true
			case ch == inString:
				inString = 0
			}
			continue
		}
		switch ch {
		case '"', '\'':
			inString = ch
		case '{', '[':
			depth++
		case '}', ']':
			depth--
		case key[0]:
			if depth == 1 && strings.HasPrefix(table[i:], key) {
				rest := table[i+len(key):]
				trimmed := strings.TrimLeft(rest, " \t")
				if strings.HasPrefix(trimmed, "=") {
					rest = strings.TrimLeft(trimmed[1:], " \t")
					if len(rest) > 0 && (rest[0] == '"' || rest[0] == '\'') {
						q := rest[:1]
						if closing := strings.IndexByte(rest[1:], q[0]); closing >= 0 {
							literal := rest[:closing+2]
							name, err := strconv.Unquote(literal)
							if err != nil {
								name = strings.Trim(literal, q)
							}
							return name, true
						}
					}
				}
			}
		}
	}
	return "", false
}

type docLine struct {
	text       string
	start, end int // byte offsets including the trailing newline
}

func splitLines(s string) []docLine {
	var out []docLine
	offset := 0
	for _, part := range strings.SplitAfter(s, "\n") {
		if part == "" {
			continue
		}
		out = append(out, docLine{text: strings.TrimRight(part, "\r\n"), start: offset, end: offset + len(part)})
		offset += len(part)
	}
	return out
}

func indices(lines []docLine, want string) []int {
	var out []int
	for i, l := range lines {
		if strings.TrimSpace(l.text) == want {
			out = append(out, i)
		}
	}
	return out
}

func scopeEnd(lines []docLine, header int) int {
	for i := header + 1; i < len(lines); i++ {
		if strings.HasPrefix(strings.TrimSpace(lines[i].text), "[") {
			return i
		}
	}
	return len(lines)
}

// findAssignment returns the line index of "name =" within [start,end).
func findAssignment(lines []docLine, start, end int, name string) (int, bool) {
	for i := start; i < end; i++ {
		key, ok := assignmentKey(lines[i].text)
		if ok && key == name {
			return i, true
		}
	}
	return 0, false
}

func assignmentKey(text string) (string, bool) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") {
		return "", false
	}
	eq := strings.IndexByte(trimmed, '=')
	if eq <= 0 {
		return "", false
	}
	key := strings.Trim(strings.TrimSpace(trimmed[:eq]), `"'`)
	if key == "" || strings.ContainsAny(key, " \t#[]") {
		return "", false
	}
	return key, true
}

// valueSpan scans an array value from its opening bracket, tolerating nested
// brackets and quoted strings across lines, and refuses comments, multiline
// strings or unbalanced structures as ambiguous.
func valueSpan(raw string, offset int) (int, bool) {
	depth := 0
	inString := byte(0)
	escaped := false
	for pos := offset; pos < len(raw); pos++ {
		ch := raw[pos]
		switch {
		case inString != 0:
			switch {
			case escaped:
				escaped = false
			case ch == '\\' && inString == '"':
				escaped = true
			case ch == inString:
				inString = 0
			}
		case ch == '"' || ch == '\'':
			if strings.HasPrefix(raw[pos:], `"""`) || strings.HasPrefix(raw[pos:], "'''") {
				return 0, false
			}
			inString = ch
		case ch == '#':
			return 0, false
		case ch == '[':
			depth++
		case ch == ']':
			depth--
			if depth == 0 {
				return pos + 1, true
			}
			if depth < 0 {
				return 0, false
			}
		case (ch == '\n' || ch == '\r') && depth == 0:
			return 0, false
		}
	}
	return 0, false
}

// validateShape is the structural guard: parseable TOML with the sidebar
// tables present. Native limits stay with the production validator.
func validateShape(data []byte) error {
	var root map[string]any
	if err := toml.Unmarshal(data, &root); err != nil {
		return ErrInvalidTOML
	}
	ui, ok := root["ui"].(map[string]any)
	if !ok {
		return ErrInvalidTOML
	}
	_, ok = ui["sidebar"].(map[string]any)
	if !ok {
		return ErrInvalidTOML
	}
	return nil
}
