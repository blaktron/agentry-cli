package policy

import (
	"strings"
	"testing"
)

func TestTheModelBlockTakesEachEffortLevelAndNoOther(t *testing.T) {
	for _, level := range append([]string{""}, Efforts...) {
		p := Default()
		p.Model.Effort = level
		if err := p.Validate(); err != nil {
			t.Errorf("effort %q: %v", level, err)
		}
	}
	for _, level := range []string{"High", "minimal", "none", "medium ", "5"} {
		p := Default()
		p.Model.Effort = level
		err := p.Validate()
		if err == nil || !strings.Contains(err.Error(), "model.effort") || !strings.Contains(err.Error(), "low, medium, high, xhigh, max") {
			t.Errorf("effort %q: %v", level, err)
		}
	}
}

func TestTheEffortIsKeptThroughASaveAndRead(t *testing.T) {
	p, path := loadDefault(t)
	p.Model.Effort = "xhigh"
	text, back := saveAndRead(t, p, path)
	if back.Model.Effort != "xhigh" || !strings.Contains(text, "effort: xhigh") {
		t.Fatalf("read back %q from:\n%s", back.Model.Effort, text)
	}
	// The saved model the block stands for carries it too.
	_, models, def := back.SavedModels()
	for _, m := range models {
		if m.ID == def && m.Effort != "xhigh" {
			t.Errorf("the default saved model: %+v", m)
		}
	}
}

func TestASavedModelCarriesItsOwnEffort(t *testing.T) {
	p, path := loadDefault(t)
	sm, err := p.AddModel(SavedModel{Name: "thorough", Provider: "anthropic", Model: "claude-opus-5-5", Effort: "max"})
	if err != nil {
		t.Fatal(err)
	}
	_, back := saveAndRead(t, p, path)
	_, models, _ := back.SavedModels()
	found := false
	for _, m := range models {
		if m.ID == sm.ID {
			found = true
			if m.Effort != "max" {
				t.Errorf("the saved model read back: %+v", m)
			}
		}
	}
	if !found {
		t.Fatalf("the saved model is gone: %+v", models)
	}
	// A run on it is compiled with its effort.
	view, err := back.ModelView(sm)
	if err != nil || view.Effort != "max" {
		t.Errorf("the run's view of the saved model: %+v, %v", view, err)
	}
	if _, err := p.AddModel(SavedModel{Name: "odd", Provider: "anthropic", Model: "x", Effort: "extreme"}); err == nil || !strings.Contains(err.Error(), `effort "extreme"`) {
		t.Errorf("a saved model with an unknown effort: %v", err)
	}
}

func TestAChangeToTheModelBlocksEffortMovesTheDefaultSavedModel(t *testing.T) {
	p, path := loadDefault(t)
	if _, err := p.AddModel(SavedModel{Name: "haiku", Provider: "anthropic", Model: "claude-haiku-5-5"}); err != nil {
		t.Fatal(err)
	}
	p.Model.Effort = "low"
	_, back := saveAndRead(t, p, path)
	if got := back.DefaultModel(); got.Effort != "low" || back.Model.Effort != "low" {
		t.Fatalf("the default after the model block's effort changed: %+v, model %+v", got, back.Model)
	}
}

func TestAHarnessBlocksSavedModelTakesTheModelBlocksEffort(t *testing.T) {
	p := Default()
	p.Model.Effort = "medium"
	p.Harness = map[string]HarnessPolicy{"claude-plus": {Model: "claude-haiku-5-5"}}
	_, models, _ := p.SavedModels()
	if len(models) != 2 {
		t.Fatalf("models = %+v", models)
	}
	for _, m := range models {
		if m.Effort != "medium" {
			t.Errorf("%s: effort %q", m.Name, m.Effort)
		}
	}
}
