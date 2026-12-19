package controller

import (
	"net/http"
	"slices"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	pluginruntime "github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
)

// wisImageModel describes one ready image model of the current user's groups.
type wisImageModel struct {
	ID                    string   `json:"id"`
	PluginKey             string   `json:"plugin_key"`
	SupportedOperations   []string `json:"supported_operations"`
	SupportsAspectRatio   bool     `json:"supports_aspect_ratio"`
	SupportedAspectRatios []string `json:"supported_aspect_ratios,omitempty"`
	DefaultSize           string   `json:"default_size,omitempty"`
}

// ListWisImageModels is GET /v1/tasks/image-models. Only models whose enabled
// type-62 channel exists and whose task price is valid are returned.
func ListWisImageModels(c *gin.Context) {
	groups, err := getModelListGroups(c)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "get user group failed"})
		return
	}
	policy := requestModelListPolicy(c)
	generation := pluginruntime.DefaultRegistry.Generation()
	channels := wisImageChannelModels(groups.ownerGroups)
	models := make([]string, 0, len(channels))
	for name := range channels {
		models = append(models, name)
	}
	slices.Sort(models)
	entries := make([]wisImageModel, 0, len(models))
	for _, name := range models {
		// Token model limits still apply; the chat model-list pricing policy
		// does not: this endpoint has its own task pricing gate below.
		if policy.limited && !policy.models[name] && !policy.models[ratio_setting.RoutingMatchModelName(name)] {
			continue
		}
		owner, ok := generation.GetByModel(name)
		// Capabilities come from the plugin's declaration, never from a model
		// name suffix; a plugin without the declaration is not ready here.
		if !ok || !owner.Meta.HasTaskPart() || !common.IsImageGenerationModel(name) || owner.Meta.ImageCapabilities == nil {
			continue
		}
		if !wisTaskPriceReady(owner, name) {
			continue
		}
		capabilities := owner.Meta.ImageCapabilities
		entries = append(entries, wisImageModel{
			ID: name, PluginKey: owner.Meta.Key,
			SupportedOperations:   slices.Clone(capabilities.Operations),
			SupportsAspectRatio:   len(capabilities.AspectRatios) > 0,
			SupportedAspectRatios: slices.Clone(capabilities.AspectRatios),
			DefaultSize:           capabilities.DefaultSize,
		})
	}
	c.JSON(http.StatusOK, gin.H{"object": "list", "data": entries})
}

// wisImageChannelModels lists models served by enabled type-62 channels of the
// user's groups. The ability table is the same one channel selection reads.
func wisImageChannelModels(groups []string) map[string]bool {
	rows, err := model.GetAllEnableAbilityWithChannels()
	if err != nil {
		return nil
	}
	result := make(map[string]bool)
	for _, row := range rows {
		if row.ChannelType == constant.ChannelTypeTaskPlugin && slices.Contains(groups, row.Group) {
			result[row.Model] = true
		}
	}
	return result
}

// wisTaskPriceReady mirrors the task-submit pricing gate: a valid task
// expression, or a per-call price when no expression is configured. A plugin
// that also relays the model needs its own task price, never a chat price.
func wisTaskPriceReady(plugin *pluginruntime.LoadedPlugin, name string) bool {
	expression, overridden, exists := billing_setting.ResolveTaskBillingExpr(plugin.Meta.Key, name, "")
	relaysModel := plugin.Meta.RelaysModel(name)
	if exists {
		schema, _ := plugin.Meta.UsageForModels(name)
		return !billingexpr.UsesFixedPricing(expression) &&
			billing_setting.TaskExprCompatible(expression, schema) &&
			billing_setting.TaskPriceExpr(expression, overridden, relaysModel)
	}
	if billing_setting.GetBillingMode(name) == billing_setting.BillingModeTieredExpr {
		return false
	}
	if _, perCall := ratio_setting.GetModelPrice(name, false); perCall {
		return true
	}
	_, perCall := ratio_setting.GetDefaultModelPriceMap()[name]
	return perCall
}
