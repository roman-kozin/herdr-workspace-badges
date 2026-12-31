package setup

import (
	"bytes"
	"os"

	"github.com/pelletier/go-toml/v2"
	"github.com/roman-kozin/herdr-workspace-badges/internal/doctor"
)

const defaultShortcut = `
[[keys.command]]
key = "prefix+f12"
type = "plugin_action"
command = "herdr-workspace-badges.change-badge"
description = "Change Badge"
`

type PopupPlan struct {
	Target              *Target
	Info                os.FileInfo
	Original, Candidate []byte
	Digest              string
	Ready, AddsShortcut bool
}

func PlanPopup(path string, ops Ops) (PopupPlan, error) {
	t, err := ResolveConfig(path)
	if err != nil {
		return PopupPlan{}, err
	}
	data, info, err := t.ReadSetup(ops)
	if err != nil {
		return PopupPlan{}, err
	}
	p := PopupPlan{Target: t, Info: info, Original: data, Candidate: data, Ready: info != nil && len(doctor.CheckTOML(data)) == 0}
	if !p.Ready {
		input := data
		if info == nil {
			input = StandardSkeleton()
		}
		p.Candidate, _, err = Preview(input, ModeSetup)
		if err != nil {
			return PopupPlan{}, err
		}
		if len(doctor.CheckTOML(p.Candidate)) != 0 {
			return PopupPlan{}, ErrAmbiguousDoc
		}
		var config map[string]any
		if err := toml.Unmarshal(p.Candidate, &config); err != nil {
			return PopupPlan{}, ErrInvalidTOML
		}
		// shortcut: custom keys may alias or displace native bindings; skip until their full effective registry can be queried.
		// The v0.9.5 built-in registry does not bind prefix+f12.
		if _, customized := config["keys"]; !customized {
			p.Candidate = append(bytes.Clone(p.Candidate), defaultShortcut...)
			p.AddsShortcut = true
		}
	}
	p.Digest, err = t.Proof(info, data, p.Candidate)
	return p, err
}

func (p PopupPlan) Apply(ops Ops) (Result, error) {
	if p.Info == nil {
		return p.Target.ApplyCreate(p.Candidate, ops)
	}
	return p.Target.applyCandidate(p.Info, p.Original, p.Candidate, ops)
}
