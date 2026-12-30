package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/roman-kozin/herdr-workspace-badges/internal/doctor"
	"github.com/roman-kozin/herdr-workspace-badges/internal/hook"
)

var doctorMessages = map[string]string{
	"missing":               "No config file found. Check the invocation's config selection and create the intended file if needed.",
	"unavailable":           "Input could not be checked. Use a readable, safe regular config file with explicit sidebar rows.",
	"missing_rows":          "Sidebar rows are not configured. Run Setup or add the layout manually.",
	"invalid_toml":          "TOML cannot be parsed; sidebar rows were not checked. Correct the TOML syntax.",
	"invalid_shape":         "Sidebar structure is invalid; layouts were not checked. Correct the indicated field type.",
	"row_limit":             "Herdr can reject this layout. Use at most 16 rows.",
	"token_limit":           "Herdr can reject this row. Use at most 16 tokens.",
	"rule_limit":            "Herdr can reject this token. Use at most 16 rules.",
	"non_text_rules":        "Herdr can reject rules on this token. Remove its rules.",
	"invalid_fg":            "Herdr can reject this color. Use #RGB or #RRGGBB.",
	"duplicate":             "The marker can render repeatedly. Keep one occurrence in this layout.",
	"missing_marker_config": "This marker cannot render in this layout. Add one occurrence.",
	"endpoint":              "The local API endpoint could not be verified. Select the intended API socket and retry.",
	"snapshot":              "A complete Herdr API snapshot was not accepted. Verify the local session and retry.",
	"ambiguous_worktree":    "Multiple primary Workspaces prevent inheritance. Review the Worktree grouping; do not overwrite marks.",
	"invalid_marker_set":    "Unexpected or multiple reserved marker keys prevent a safe match. Review the reserved metadata with its writer.",
	"residual_marker":       "A visible marker has no eligible assignment here. Review ownership before changing it.",
	"conflicting_marker":    "The marker disagrees with the assignment. Review ownership with its writer; do not overwrite it.",
	"missing_marker":        "An assignment has no visible marker, as after Clear. Use Refresh if restoring visibility is intended.",
	"invalid_state":         "The assignment is malformed. Review the reserved metadata with its writer; do not overwrite it.",
	"duplicate_slot":        "Multiple assignments claim one slot. Review the conflicting objects; do not pick a winner automatically.",
	"residual_state":        "A non-root object holds assignment state. Review its role and ownership before changing it.",
	"lost_state":            "Reserved metadata remains without an assignment. Review ownership; a lost pin cannot be inferred.",
	"empty_root":            "A fully empty root has no assignment. Use Refresh to request an automatic slot.",
	"capacity":              "The object lacks room within the 32-key metadata limit. Ask the relevant metadata owners to free capacity.",
}

func runDoctor(out io.Writer, env func(string) string, lookup func(string) (string, bool), parent int) error {
	action := false
	for _, key := range []string{"HERDR_PLUGIN_ACTION_ID", "HERDR_PLUGIN_CONTEXT_JSON", "HERDR_PLUGIN_EVENT", "HERDR_PLUGIN_EVENT_JSON", "HERDR_PLUGIN_ID", "HERDR_PLUGIN_STATE_DIR", "HERDR_PLUGIN_CONFIG_DIR", "HERDR_PLUGIN_ROOT"} {
		_, present := lookup(key)
		action = action || present || env(key) != ""
	}
	if action {
		var inv struct {
			Correlation string `json:"correlation_id"`
		}
		raw := env("HERDR_PLUGIN_CONTEXT_JSON")
		_, hasEvent := lookup("HERDR_PLUGIN_EVENT")
		_, hasEventJSON := lookup("HERDR_PLUGIN_EVENT_JSON")
		if env("HERDR_PLUGIN_ACTION_ID") != "doctor" || hasEvent || hasEventJSON || env("HERDR_PLUGIN_EVENT") != "" || env("HERDR_PLUGIN_EVENT_JSON") != "" || len(raw) > 1<<20 || json.Unmarshal([]byte(raw), &inv) != nil || inv.Correlation == "" {
			return errors.New("invalid Doctor action context")
		}
	}

	var report strings.Builder
	failed := false
	section := func(title, scope, problem string, findings int, details func(func(string, string, string))) {
		fmt.Fprintf(&report, "%s (%s)\n", title, scope)
		if problem != "" {
			if message, ok := doctorMessages[problem]; ok {
				problem = message
			}
			fmt.Fprintf(&report, "UNCHECKED: %s\n", problem)
			failed = true
			return
		}
		if findings == 0 {
			report.WriteString("OK: no issues in the checks performed.\n")
			return
		}
		failed = true
		count := 0
		details(func(status, coordinate, cause string) {
			// Each section has its own output budget, so neither hides the other.
			if count < 60 {
				fmt.Fprintf(&report, "%s %s: %s\n", status, coordinate, doctorMessages[cause])
			}
			count++
		})
		if count > 60 {
			fmt.Fprintf(&report, "UNCHECKED: %d additional findings omitted from this report.\n", count-60)
		}
	}
	cf, cp := doctor.File(lookup)
	section("Config file", "invocation environment; not live or full native validation", cp, len(cf), func(emit func(string, string, string)) {
		for _, f := range cf {
			where := f.Layout
			if f.Override != 0 {
				where += fmt.Sprintf(" override #%d", f.Override)
			}
			for _, pos := range []struct {
				name string
				n    int
			}{{"row", f.Row}, {"token", f.Token}, {"rule", f.Rule}} {
				if pos.n != 0 {
					where += fmt.Sprintf(" %s %d", pos.name, pos.n)
				}
			}
			status, cause := "WARN", f.Cause
			if cause == "missing" {
				cause = "missing_marker_config"
			}
			if cause == "unavailable" || cause == "missing_rows" || cause == "invalid_toml" || cause == "invalid_shape" {
				status = "UNCHECKED"
			}
			emit(status, strings.TrimSpace(where+" "+f.Key), cause)
		}
	})
	live, lp := hook.Inspect(context.Background(), env("HERDR_SOCKET_PATH"), parent, !action)
	section("Live API", "one snapshot; object numbers apply only to this report", lp, len(live), func(emit func(string, string, string)) {
		for _, f := range live {
			emit("WARN", fmt.Sprintf("%s #%d %s", f.Kind, f.Object, f.Key), f.Cause)
		}
	})
	if _, err := io.WriteString(out, report.String()); err != nil {
		return errors.New("could not write Doctor report")
	}
	if failed {
		return errDoctorFindings
	}
	return nil
}

var errDoctorFindings = errors.New("Doctor reported findings or unchecked input")
