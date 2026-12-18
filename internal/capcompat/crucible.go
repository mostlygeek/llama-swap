package capcompat

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/hint"
)

// crucibleProber reads Crucible's model listing. Its capabilities object
// reports whether image input is loaded; the other Crucible-specific flags do
// not map onto llama-swap capabilities.
type crucibleProber struct{}

var _ Prober = crucibleProber{}

func (crucibleProber) Name() string                          { return "crucible" }
func (crucibleProber) Upstream(ModelsResponse) hint.Upstream { return hint.Crucible }
func (crucibleProber) Matches(models ModelsResponse) bool {
	return strings.EqualFold(models.OwnedBy(), "crucible")
}

func (crucibleProber) Probe(_ context.Context, _ *Client, models ModelsResponse, modelName string) (config.ModelCapConfig, error) {
	caps := listingOnlyCaps(models, modelName)
	entry, found := models.Find(modelName)
	if !found || len(entry.Capabilities) == 0 {
		return caps, nil
	}
	var capabilities struct {
		Vision bool `json:"vision"`
	}
	if err := json.Unmarshal(entry.Capabilities, &capabilities); err != nil {
		return config.ModelCapConfig{}, err
	}
	if capabilities.Vision {
		caps.In = append(caps.In, "image")
	}
	return caps, nil
}
