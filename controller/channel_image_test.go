package controller

import (
	"testing"

	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestImageChannelRevisionBuilder_OnlyTaskPluginFreezes(t *testing.T) {
	builder := imageChannelRevisionBuilder()
	bound := `{"task_plugin_key":"demo-plugin"}`

	// A bound task-plugin channel freezes a revision.
	rev, err := builder(&model.Channel{Id: 1, Type: constant.ChannelTypeTaskPlugin, Setting: &bound})
	require.NoError(t, err)
	require.NotNil(t, rev)
	assert.Equal(t, "task-plugin/v1", rev.AdapterVersion)

	// A task-plugin channel without a binding is a hard error: its tasks could
	// never resolve a plugin.
	_, err = builder(&model.Channel{Id: 2, Type: constant.ChannelTypeTaskPlugin})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "task plugin binding is required")

	// Every other channel type freezes nothing.
	for _, channelType := range []int{constant.ChannelTypeOpenAI, constant.ChannelTypeAnthropic} {
		rev, err = builder(&model.Channel{Id: 3, Type: channelType})
		require.NoError(t, err)
		assert.Nil(t, rev, "type %d must not get a revision", channelType)
	}
}

// TestMergeChannelPatchIntoOrigin_FinalState covers the merge invariant: a
// field omitted from the request inherits the origin value, while a field
// present in the request (even null) is honored as the patch intent and is
// listed as a NULL column so GORM's zero-skip cannot keep the old value.
func TestMergeChannelPatchIntoOrigin_FinalState(t *testing.T) {
	originURL := "https://origin.example"
	ch := PatchChannel{Channel: model.Channel{Models: "m"}}
	mergeChannelPatchIntoOrigin(&ch, &model.Channel{
		Type:    constant.ChannelTypeOpenAI,
		BaseURL: &originURL,
	}, map[string]any{"models": "m"})
	assert.Equal(t, constant.ChannelTypeOpenAI, ch.Type, "omitted type must inherit origin")
	require.NotNil(t, ch.BaseURL)
	assert.Equal(t, originURL, *ch.BaseURL, "omitted base_url must inherit origin")
	assert.NotContains(t, collectNullColumns(&ch, map[string]any{"models": "m"}), "base_url")

	ch = PatchChannel{Channel: model.Channel{Type: constant.ChannelTypeOpenAI}}
	mergeChannelPatchIntoOrigin(&ch, &model.Channel{
		Type:    constant.ChannelTypeOpenAI,
		BaseURL: &originURL,
	}, map[string]any{"base_url": nil})
	assert.Nil(t, ch.BaseURL, "explicit null must not be overridden by origin")
	assert.Contains(t, collectNullColumns(&ch, map[string]any{"base_url": nil}), "base_url")
}
