package actions

import (
	"testing"

	"github.com/daptin/daptin/server/actionresponse"
)

func TestLLMDecisionActionRejectsInvalidInputBeforeInvocation(t *testing.T) {
	performer := &llmDecisionActionPerformer{}
	for _, input := range []map[string]interface{}{
		{},
		{"model": "model", "state": nil, "questions": map[string]interface{}{}},
		{"model": "model", "stream": false},
		{"model": "model", "extra_params": map[string]interface{}{}},
		{"model": "model", "max_output_tokens": 10},
		{"model": "model", "state": "invoice", "questions": map[string]interface{}{"q": map[string]interface{}{"type": "noul", "instructions": "Review?", "unexpected": true}}},
	} {
		_, _, failures := performer.DoAction(actionresponse.Outcome{}, input, nil)
		if len(failures) != 1 {
			t.Fatalf("invalid input reached invocation: %#v %v", input, failures)
		}
	}
	if _, err := NewLLMDecisionPerformer(nil, nil); err == nil {
		t.Fatal("accepted missing gateway")
	}
}
