package capcompat

import (
	"context"
	"strings"

	"github.com/mostlygeek/llama-swap/internal/config"
)

// hipfireProber recognises Hipfire's listing. Hipfire does not publish a
// context length, so only the listing's own capabilities are advertised
// (upstream #1288).
type hipfireProber struct{}

var _ Prober = hipfireProber{}

func (hipfireProber) Name() string { return "hipfire" }

func (hipfireProber) Matches(models ModelsResponse) bool {
	return strings.EqualFold(models.OwnedBy(), "hipfire")
}

func (hipfireProber) Probe(_ context.Context, _ *Client, models ModelsResponse, modelName string) (config.ModelCapConfig, error) {
	return listingOnlyCaps(models, modelName), nil
}
