package hook

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"unicode/utf8"
)

// encoding/json normally accepts duplicate fields with last-writer-wins.
// That is unsafe for decisions based on the absence of an ID or token.
func decode(data []byte, out any) error {
	if !utf8.Valid(data) {
		return errWire
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	if !uniqueValue(d, 0) {
		return errWire
	}
	if _, err := d.Token(); err != io.EOF {
		return errWire
	}
	if json.Unmarshal(data, out) != nil {
		return errWire
	}
	return nil
}

func uniqueValue(d *json.Decoder, depth int) bool {
	if depth > 128 {
		return false
	}
	v, err := d.Token()
	if err != nil {
		return false
	}
	switch v {
	case json.Delim('{'):
		keys := make(map[string]bool)
		for d.More() {
			tok, err := d.Token()
			k, ok := tok.(string)
			k = strings.ToLower(k)
			if err != nil || !ok || keys[k] || !uniqueValue(d, depth+1) {
				return false
			}
			keys[k] = true
		}
		v, err = d.Token()
		return err == nil && v == json.Delim('}')
	case json.Delim('['):
		for d.More() {
			if !uniqueValue(d, depth+1) {
				return false
			}
		}
		v, err = d.Token()
		return err == nil && v == json.Delim(']')
	default:
		return true
	}
}
