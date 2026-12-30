package actions

import (
	"errors"
	"fmt"

	"github.com/artpar/api2go/v2"
	"github.com/daptin/daptin/server/actionresponse"
	"github.com/daptin/daptin/server/llm"
	"github.com/daptin/daptin/server/resource"
	"github.com/daptin/llmgateway/contract"
	"github.com/daptin/llmgateway/protocol/openai"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

type llmDecisionActionPerformer struct {
	gateway *llm.Gateway
	cruds   map[string]*resource.DbResource
}

func (performer *llmDecisionActionPerformer) Name() string { return "$llm.decision" }

func (performer *llmDecisionActionPerformer) DoAction(outcome actionresponse.Outcome, input map[string]interface{}, transaction *sqlx.Tx) (api2go.Responder, []actionresponse.ActionResponse, []error) {
	model, _ := input["model"].(string)
	if model == "" {
		return nil, nil, []error{errors.New("model is required")}
	}
	for _, field := range []string{"stream", "extra_params", "max_tokens", "max_output_tokens", "max_completion_tokens"} {
		if _, exists := input[field]; exists {
			return nil, nil, []error{fmt.Errorf("$llm.decision does not support %s", field)}
		}
	}
	payload, err := json.Marshal(map[string]interface{}{"model": model, "state": input["state"], "questions": input["questions"]})
	if err != nil {
		return nil, nil, []error{err}
	}
	request, err := openai.DecodeDecisionRequest(contract.ID(uuid.Must(uuid.NewV7()).String()), payload)
	if err != nil {
		return nil, nil, []error{err}
	}
	response, err := invokeLLMAction(performer.gateway, performer.cruds, input, transaction, request)
	if err != nil {
		return nil, nil, []error{err}
	}
	if response.Decision == nil {
		return nil, nil, []error{errors.New("LLM gateway returned no decision response")}
	}
	// Outcome expressions consume ordinary JSON values, as resource results do.
	encoded, err := json.Marshal(response.Decision.Answers)
	if err != nil {
		return nil, nil, []error{err}
	}
	var answers map[string]interface{}
	if err := json.Unmarshal(encoded, &answers); err != nil {
		return nil, nil, []error{err}
	}
	result := map[string]interface{}{"model": response.Model, "upstream_model": response.Decision.UpstreamModel, "answers": answers, "usage": gatewayUsageResponse(response.Usage)}
	return api2go.Response{Res: api2go.NewApi2GoModelWithData("$llm.decision.response", nil, 0, nil, result)}, []actionresponse.ActionResponse{{ResponseType: outcome.Type, Attributes: result}}, nil
}

func NewLLMDecisionPerformer(cruds map[string]*resource.DbResource, gateway *llm.Gateway) (actionresponse.ActionPerformerInterface, error) {
	if gateway == nil {
		return nil, errors.New("LLM gateway is required")
	}
	return &llmDecisionActionPerformer{gateway: gateway, cruds: cruds}, nil
}
