package capcompat

import (
	"context"
	"strings"

	"github.com/mostlygeek/llama-swap/internal/config"
)

// fastFlowLMProber recognises FastFlowLM's listing. FastFlowLM reports its
// owner even in versions that omit the context length, so the match keeps
// working there (upstream #1369).
type fastFlowLMProber struct{}

var _ Prober = fastFlowLMProber{}

func (fastFlowLMProber) Name() string { return "fastflowlm" }

func (fastFlowLMProber) Matches(models ModelsResponse) bool {
	return strings.EqualFold(models.OwnedBy(), "FastFlowLM")
}

func (fastFlowLMProber) Probe(_ context.Context, _ *Client, models ModelsResponse, modelName string) (config.ModelCapConfig, error) {
	return listingOnlyCaps(models, modelName), nil
}
