package controller

import (
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	pluginruntime "github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/gin-gonic/gin"
)

// ResolveAutoTaskPluginKey is the entry middleware of POST /v1/tasks/_auto.
// It reads model from JSON, form or multipart and pins the owning plugin key
// as c.Param("key"), so the native submit middleware, Distribute and RelayTask
// run unchanged. Those stages still validate the model, rewrite its spelling,
// apply the identity filter and set every billing and relay context field.
func ResolveAutoTaskPluginKey() gin.HandlerFunc {
	return func(c *gin.Context) {
		var requestBody map[string]any
		if err := common.UnmarshalBodyReusable(c, &requestBody); err != nil {
			status := http.StatusBadRequest
			if common.IsRequestBodyTooLargeError(err) {
				status = http.StatusRequestEntityTooLarge
			}
			c.AbortWithStatusJSON(status, gin.H{"error": gin.H{"message": err.Error(), "type": "invalid_request_error"}})
			return
		}
		modelName, _ := requestBody["model"].(string)
		if strings.TrimSpace(modelName) == "" {
			c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "model is required", "type": "invalid_request_error"}})
			return
		}
		generation := pluginruntime.DefaultRegistry.Generation()
		declared := modelName
		if canonical, found := generation.CanonicalModel(modelName); found {
			declared = canonical
		}
		var candidates []*pluginruntime.LoadedPlugin
		for _, plugin := range generation.PluginsByModel(declared) {
			if plugin != nil && plugin.Meta.HasTaskPart() {
				candidates = append(candidates, plugin)
			}
		}
		if len(candidates) == 0 {
			if target, found := model.ResolveTaskModelAlias(generation, modelName); found {
				if owner, ok := generation.Get(target.PluginKey); ok && owner.Meta.HasTaskPart() {
					candidates = append(candidates, owner)
				}
			}
		}
		if len(candidates) == 0 {
			c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "task plugin not found", "type": "invalid_request_error"}})
			return
		}
		c.Params = append(c.Params, gin.Param{Key: "key", Value: candidates[0].Meta.Key})
		if len(candidates) > 1 {
			c.Set(pluginruntime.ContextKeyPinnedPlugin, pluginruntime.PinnedPlugin{
				Generation: generation,
				Plugin:     candidates[0],
				Candidates: candidates,
			})
		}
		c.Next()
	}
}
