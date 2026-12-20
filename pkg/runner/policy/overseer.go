package policy

import (
	"fmt"
	"strings"
)

// OverseerOff is what `agentry harness overseer` and `--overseer` take to
// turn the overseer off.
const OverseerOff = "off"

// DefaultOverseerCheckEvery is how many of the run's calls pass between
// the overseer's periodic checks when the policy names none.
const DefaultOverseerCheckEvery = 8

// OverseerPolicy is the overseer of the Agentry harness: a second model
// that reads the whole conversation as one view of its own and advises the
// run's model. It is off when the policy has no such block.
type OverseerPolicy struct {
	// Model is the saved model that is the overseer, by its id or name.
	Model string `yaml:"model"`
	// Summary, Rungs and Ending turn an occasion off when false: whether the
	// overseer writes the run's summaries, words the loop ladder's
	// messages, and reads the run against its task when a turn would end.
	// Unset is on.
	Summary *bool `yaml:"summary,omitempty"`
	Rungs   *bool `yaml:"rungs,omitempty"`
	Ending  *bool `yaml:"ending,omitempty"`
	// CheckEvery is the number of the run's calls between the overseer's
	// periodic checks; 0 turns them off. Unset is DefaultOverseerCheckEvery.
	CheckEvery *int `yaml:"checkEvery,omitempty"`
}

// on is whether an occasion is on: unset is.
func on(b *bool) bool { return b == nil || *b }

// SummaryOn, RungsOn and EndingOn say whether each occasion is on.
func (o *OverseerPolicy) SummaryOn() bool { return o != nil && on(o.Summary) }
func (o *OverseerPolicy) RungsOn() bool   { return o != nil && on(o.Rungs) }
func (o *OverseerPolicy) EndingOn() bool  { return o != nil && on(o.Ending) }

// Every is the number of calls between periodic checks, 0 for none.
func (o *OverseerPolicy) Every() int {
	switch {
	case o == nil:
		return 0
	case o.CheckEvery == nil:
		return DefaultOverseerCheckEvery
	}
	return *o.CheckEvery
}

// Occasions names the occasions that are on, as a sentence says them.
func (o *OverseerPolicy) Occasions() string {
	var on []string
	if o.SummaryOn() {
		on = append(on, "summaries")
	}
	if o.RungsOn() {
		on = append(on, "loop messages")
	}
	if o.EndingOn() {
		on = append(on, "the reading of a turn's end")
	}
	if n := o.Every(); n > 0 {
		on = append(on, fmt.Sprintf("a check every %d calls", n))
	}
	if len(on) == 0 {
		return "no occasion"
	}
	return strings.Join(on, ", ")
}

// Fingerprint is the settings as a plan records them, so a plan compiled
// for other settings is compiled again.
func (o *OverseerPolicy) Fingerprint() string {
	return fmt.Sprintf("summary=%t,rungs=%t,ending=%t,every=%d", o.SummaryOn(), o.RungsOn(), o.EndingOn(), o.Every())
}

// Overseer is the saved model the policy names as the overseer, as the
// compiler reads a model, with the settings. ok is false when the policy
// has none.
func (p *Policy) Overseer() (model Model, settings *OverseerPolicy, ok bool, err error) {
	if p == nil || p.OverseerBlock == nil || strings.TrimSpace(p.OverseerBlock.Model) == "" {
		return Model{}, nil, false, nil
	}
	sm, found := p.FindModel(p.OverseerBlock.Model)
	if !found {
		return Model{}, nil, false, fmt.Errorf("overseer.model %q is not a saved model on this computer", p.OverseerBlock.Model)
	}
	m, err := p.ModelView(sm)
	if err != nil {
		return Model{}, nil, false, err
	}
	return m, p.OverseerBlock, true, nil
}

// OverseerSaved is the saved model the policy names as the overseer.
func (p *Policy) OverseerSaved() (SavedModel, bool) {
	if p == nil || p.OverseerBlock == nil {
		return SavedModel{}, false
	}
	return p.FindModel(p.OverseerBlock.Model)
}

// WithOverseer is a copy of the policy with the overseer set to ref, a
// saved model's name or id, or turned off by OverseerOff, keeping the
// occasions the policy already sets. It is never saved by a run.
func (p *Policy) WithOverseer(ref string) (*Policy, error) {
	q := *p
	if strings.EqualFold(strings.TrimSpace(ref), OverseerOff) {
		q.OverseerBlock = nil
		return &q, nil
	}
	sm, ok := p.FindModel(ref)
	if !ok {
		return nil, fmt.Errorf("%q is not a saved model on this computer: see agentry models", ref)
	}
	block := OverseerPolicy{}
	if p.OverseerBlock != nil {
		block = *p.OverseerBlock
	}
	block.Model = sm.ID
	q.OverseerBlock = &block
	return &q, nil
}

// checkOverseer refuses an overseer block that names no saved model or a
// negative check interval.
func (p *Policy) checkOverseer() error {
	o := p.OverseerBlock
	if o == nil {
		return nil
	}
	if strings.TrimSpace(o.Model) == "" {
		return fmt.Errorf("overseer.model is required: name a saved model, or remove the overseer block")
	}
	if _, ok := p.FindModel(o.Model); !ok {
		return fmt.Errorf("overseer.model %q is not a saved model on this computer", o.Model)
	}
	if o.CheckEvery != nil && *o.CheckEvery < 0 {
		return fmt.Errorf("overseer.checkEvery must be 0 or more")
	}
	return nil
}
