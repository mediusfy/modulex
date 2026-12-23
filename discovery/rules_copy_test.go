package discovery

import (
	"testing"

	"github.com/mediusfy/modulex/provenance"
)

func TestClassificationRulesReturnsIndependentCopy(t *testing.T) {
	const cmd = "git push origin main"
	wantClass, _ := ClassifyCommand(cmd)

	rules := ClassificationRules()
	for i := range rules {
		rules[i].Class = provenance.ClassSafe
	}
	_ = append(rules, ClassificationRule{Class: provenance.ClassSafe})

	if got, _ := ClassifyCommand(cmd); got != wantClass {
		t.Fatalf("ClassifyCommand(%q) = %v after mutating a copy of the rules, want %v", cmd, got, wantClass)
	}
}
