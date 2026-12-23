package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/GrayCodeAI/relay/catalog"
	"github.com/GrayCodeAI/relay/catalog/registry"
	"github.com/GrayCodeAI/relay/provider/core"
)

// offeringPrice returns an offering's rates per million tokens. A deployment
// on the user's own machine charges nothing. known is false when the price
// isn't known, which is never the same as free.
func offeringPrice(compiled *catalog.CompiledCatalog, offering catalog.ModelOffering) (input, output float64, known bool) {
	if compiled.DeploymentsByID[offering.DeploymentID].Local {
		return 0, 0, true
	}
	return offering.Pricing.PerMillion()
}

// inputTokenPrice returns the listed USD price of one input token at a
// provider, or 0 when it is free or unknown.
func (e *Engine) inputTokenPrice(providerID, modelID string) float64 {
	compiled, err := e.loadCatalog(context.Background(), false)
	spec, ok := registry.SpecByProviderID(providerID)
	if err != nil || !ok {
		return 0
	}
	if canonical, ok := compiled.CanonicalModelForAliasOrID(modelID); ok {
		modelID = canonical
	}
	for _, offering := range compiled.OfferingsByDeployment[spec.DeploymentID] {
		if offering.CanonicalModelID == modelID || offering.NativeModelID == modelID {
			input, _, _ := offeringPrice(compiled, offering)
			return input / 1_000_000
		}
	}
	return 0
}

// entryPrice returns the rates of a listed model: its own when it carries
// them, else those of the provider's catalog offering.
func entryPrice(compiled *catalog.CompiledCatalog, providerID, canonicalID string, entry catalog.ModelCatalogEntry) (input, output float64, known bool) {
	input, output = entry.InputPricePer1M, entry.OutputPricePer1M
	switch {
	case input < 0 || output < 0: // the live listings' mark for "not published"
		return 0, 0, false
	case input > 0 || output > 0:
		return input, output, true
	}
	if spec, ok := registry.SpecByProviderID(providerID); ok {
		if spec.IsLocal {
			return 0, 0, true
		}
		if compiled != nil {
			for _, offering := range compiled.OfferingsByDeployment[spec.DeploymentID] {
				if offering.CanonicalModelID == canonicalID && offering.NativeModelID == entry.ID {
					if input, output, known = offeringPrice(compiled, offering); known {
						return input, output, true
					}
				}
			}
		}
	}
	return 0, 0, namedFree(entry.ID, entry.DisplayName)
}

// namedFree reports whether a model's name says that it costs nothing, as
// OpenRouter's ":free" variants do.
func namedFree(id, displayName string) bool {
	text := strings.ToLower(strings.TrimSpace(id) + " " + strings.TrimSpace(displayName))
	return strings.Contains(text, ":free") || strings.Contains(text, "/free") ||
		strings.HasSuffix(text, "-free") || strings.Contains(text, " free")
}

// checkMaximumCost refuses a request whose estimated cost can pass
// Preference.MaximumCostUSD on any deployment that may serve it. A price or an
// output length nobody knows can't be shown to fit, so it is refused as well.
func (e *Engine) checkMaximumCost(ctx context.Context, route Route, req GenerateRequest, stream bool) error {
	limit := req.Preference.MaximumCostUSD
	if limit == 0 {
		return nil
	}
	refuse := func(format string, args ...any) error {
		return &Error{
			Code: ErrorBudgetExceeded, Operation: "check_cost", Provider: route.Provider, Model: route.Model,
			Message: fmt.Sprintf("relay engine: the request can't be held to $%g: ", limit) + fmt.Sprintf(format, args...),
		}
	}
	if _, custom := e.customGateway(route.Provider); custom {
		return refuse("the price of %q on %q is unknown", route.Model, route.Provider)
	}
	deployments, compiled, err := e.deploymentRouter(ctx, route)
	if err != nil {
		return classify("check_cost", route, err)
	}
	candidates, err := deployments.Candidates(route.Model)
	if err != nil {
		return classify("check_cost", route, err)
	}
	for _, candidate := range candidates {
		inputRate, outputRate, known := offeringPrice(compiled, candidate.Offering)
		if !known {
			return refuse("the price of %q on %q is unknown", route.Model, candidate.DeploymentID)
		}
		input, output := worstCaseTokens(req, compiled.ModelsByID[candidate.Offering.CanonicalModelID].MaxOutput, stream)
		if output == 0 && outputRate > 0 {
			return refuse("the output of %q has no known limit; set a maximum number of output tokens", route.Model)
		}
		if cost := (float64(input)*inputRate + float64(output)*outputRate) / 1_000_000; cost > limit {
			return refuse("%q on %q could cost about $%.4f", route.Model, candidate.DeploymentID, cost)
		}
	}
	return nil
}

// worstCaseTokens estimates the most tokens a request can be billed for. A
// stream that is cut off continues in further exchanges, each of which sends
// the conversation so far again. output is 0 when nothing limits it.
func worstCaseTokens(req GenerateRequest, modelMaximum int, stream bool) (input, output int) {
	perExchange := req.Limits.MaxOutputTokens
	if perExchange <= 0 {
		perExchange = modelMaximum
	}
	if perExchange <= 0 {
		return estimateInputTokens(req), 0
	}
	exchanges, maxOutput := 1, perExchange
	if stream {
		continuations := core.DefaultContinuationConfig()
		if req.Limits.MaxContinuations > 0 {
			continuations.MaxContinuations = req.Limits.MaxContinuations
		}
		if req.Limits.MaxTotalOutputTokens > 0 {
			continuations.MaxTotalTokens = req.Limits.MaxTotalOutputTokens
		}
		exchanges, maxOutput = continuations.MaxContinuations+1, continuations.MaxTotalTokens
	}
	prompt := estimateInputTokens(req)
	for range exchanges {
		input += prompt + output
		output += perExchange
		if output >= maxOutput {
			break
		}
	}
	return input, output
}

// tokensPerImage is about what providers bill for a full-size image.
const tokensPerImage = 1600

func estimateInputTokens(req GenerateRequest) int {
	total := EstimateMessageTokens(TokenEstimateMessage{Role: "system", Content: []TokenEstimateBlock{{Type: "text", Text: req.SystemPrompt}}})
	for _, message := range req.Messages {
		blocks := []TokenEstimateBlock{{Type: "text", Text: message.Content}, {Type: "reasoning", Text: message.Thinking}}
		total += len(message.Images) * tokensPerImage
		for _, part := range message.ContentParts {
			if part.ImageURL != nil {
				total += tokensPerImage
				continue
			}
			blocks = append(blocks, TokenEstimateBlock{Type: "text", Text: part.Text})
		}
		for _, call := range message.ToolUse {
			arguments, _ := json.Marshal(call.Arguments)
			blocks = append(blocks, TokenEstimateBlock{Type: "tool-call", Name: call.Name, Arguments: string(arguments)})
		}
		for _, result := range message.ToolResults {
			blocks = append(blocks, TokenEstimateBlock{Type: "text", Text: result.Content})
		}
		total += EstimateMessageTokens(TokenEstimateMessage{Role: message.Role, Content: blocks})
	}
	if len(req.Tools) > 0 {
		total += EstimateToolsTokens(req.Tools)
	}
	return total
}
