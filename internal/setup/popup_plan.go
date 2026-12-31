package setup

import (
	"os"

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
	Ready               bool
	Shortcut            ShortcutDecision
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
		p.Candidate, p.Shortcut, err = shortcutCandidate(p.Candidate)
		if err != nil {
			return PopupPlan{}, err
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
