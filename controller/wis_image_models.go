package controller

import (
	"context"
	"net/http"
	"slices"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	pluginruntime "github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/service"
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

// wisImageChannelView is the enabled type-61 abilities of a user's groups,
// plus the brand aliases of those channels' model_mapping.
type wisImageChannelView struct {
	models  map[string]bool
	plugins map[string]map[string]bool
	aliases map[string]model.TaskAliasTarget
}

func (v *wisImageChannelView) addModelPlugin(modelName, pluginKey string) {
	v.models[modelName] = true
	if pluginKey == "" {
		return
	}
	if v.plugins[modelName] == nil {
		v.plugins[modelName] = make(map[string]bool)
	}
	v.plugins[modelName][pluginKey] = true
}

// wisImageChannelViewFor reads the same enabled-channel and enabled-ability
// conditions that channel selection uses. Disabled channels are absent.
func wisImageChannelViewFor(ctx context.Context, groups []string, generation *pluginruntime.RoutingGeneration) wisImageChannelView {
	view := wisImageChannelView{
		models:  make(map[string]bool),
		plugins: make(map[string]map[string]bool),
		aliases: make(map[string]model.TaskAliasTarget),
	}
	channels, abilities, err := model.PluginReadChannels(ctx, groups, 0)
	if err != nil || len(channels) == 0 {
		return view
	}
	ids := make([]int, 0, len(channels))
	for _, channel := range channels {
		ids = append(ids, channel.Id)
		pluginKey := channel.GetSetting().TaskPluginKey
		for _, ability := range abilities[channel.Id] {
			view.addModelPlugin(ability.Model, pluginKey)
		}
	}
	full, err := model.GetChannelsByIds(ids)
	if err != nil {
		return view
	}
	for _, channel := range full {
		if channel.Status != common.ChannelStatusEnabled {
			continue
		}
		mapping := channel.GetModelMapping()
		if mapping == "" || mapping == "{}" {
			continue
		}
		var aliases map[string]string
		if err := common.Unmarshal([]byte(mapping), &aliases); err != nil {
			continue
		}
		pluginKey := channel.GetSetting().TaskPluginKey
		for alias, declared := range aliases {
			if alias == "" || declared == "" {
				continue
			}
			if !view.models[alias] && !slices.Contains(channel.GetModels(), alias) {
				continue
			}
			if canonical, ok := generation.CanonicalModel(declared); ok {
				declared = canonical
			}
			view.aliases[alias] = model.TaskAliasTarget{
				Alias: alias, Declared: declared, PluginKey: pluginKey,
			}
			view.addModelPlugin(alias, pluginKey)
		}
	}
	return view
}

// ListWisImageModels is GET /v1/tasks/image-models. Only models whose enabled
// type-61 channel exists and whose task price is valid are returned.
func ListWisImageModels(c *gin.Context) {
	groups, err := getModelListGroups(c)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": "get user group failed"})
		return
	}
	policy := requestModelListPolicy(c)
	generation := pluginruntime.DefaultRegistry.Generation()
	view := wisImageChannelViewFor(c.Request.Context(), groups.ownerGroups, generation)
	models := make([]string, 0, len(view.models))
	for name := range view.models {
		models = append(models, name)
	}
	slices.Sort(models)
	storeEnabled := service.GetTaskArtifactStore().Enabled()
	entries := make([]wisImageModel, 0, len(models))
	for _, name := range models {
		// Token model limits still apply; the chat model-list pricing policy
		// does not: this endpoint has its own task pricing gate below.
		if policy.limited && !policy.models[name] && !policy.models[ratio_setting.RoutingMatchModelName(name)] {
			continue
		}
		declared := name
		var candidates []*pluginruntime.LoadedPlugin
		if canonical, ok := generation.CanonicalModel(name); ok {
			declared = canonical
		} else if alias, ok := view.aliases[name]; ok {
			declared = alias.Declared
			if alias.PluginKey != "" {
				if owner, found := generation.Get(alias.PluginKey); found {
					candidates = append(candidates, owner)
				}
			}
		}
		if len(candidates) == 0 {
			enabledPlugins := view.plugins[name]
			for _, candidate := range wisTaskPluginsDeclaringModel(generation, declared) {
				if len(enabledPlugins) > 0 && !enabledPlugins[candidate.Meta.Key] {
					continue
				}
				candidates = append(candidates, candidate)
			}
		}
		if !common.IsImageGenerationModel(declared) {
			continue
		}
		// Capabilities come from the plugin's declaration, never from a model
		// name suffix; pick the first enabled and priced plugin serving name.
		var owner *pluginruntime.LoadedPlugin
		for _, candidate := range candidates {
			if candidate == nil || !candidate.Meta.HasTaskPart() || candidate.Meta.ImageCapabilities == nil {
				continue
			}
			// A synchronous inline-image submission needs artifact storage before
			// the task row can be written; do not advertise it as ready without it.
			if !storeEnabled && candidate.Meta.ImageCapabilities.NeedsArtifactStorage(declared) {
				continue
			}
			if !wisTaskPriceReady(candidate, name) {
				continue
			}
			owner = candidate
			break
		}
		if owner == nil {
			continue
		}
		capabilities := owner.Meta.ImageCapabilities
		entries = append(entries, wisImageModel{
			ID: name, PluginKey: owner.Meta.Key,
			SupportedOperations:   slices.Clone(capabilities.Operations),
			SupportsAspectRatio:   len(capabilities.AspectRatios) > 0,
			SupportedAspectRatios: slices.Clone(capabilities.AspectRatios),
			DefaultSize:           capabilities.DefaultSizeFor(declared),
		})
	}
	c.JSON(http.StatusOK, gin.H{"object": "list", "data": entries})
}

func wisTaskPluginsDeclaringModel(generation *pluginruntime.RoutingGeneration, declared string) []*pluginruntime.LoadedPlugin {
	if generation == nil {
		return nil
	}
	var candidates []*pluginruntime.LoadedPlugin
	for _, plugin := range generation.Plugins() {
		if plugin != nil && plugin.Meta.HasTaskPart() && slices.Contains(plugin.Meta.Models, declared) {
			candidates = append(candidates, plugin)
		}
	}
	return candidates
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
