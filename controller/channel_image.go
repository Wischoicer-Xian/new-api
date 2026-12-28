package controller

import (
	"fmt"
	"strings"

	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
)

// imageChannelRevisionBuilder returns a channelRevisionBuilder that freezes an
// immutable revision for a task-plugin channel, whose plugin tasks freeze their
// transport and routing against it. For every other channel type the builder
// returns (nil, nil) so the transactional save skips revision creation. A task
// plugin channel without a plugin binding is a HARD error: the save must fail
// rather than persist a channel whose tasks could never resolve a plugin.
func imageChannelRevisionBuilder() model.ChannelRevisionBuilder {
	return func(channel *model.Channel) (*model.ChannelRevisionCreate, error) {
		if channel.Type != constant.ChannelTypeTaskPlugin {
			return nil, nil
		}
		if strings.TrimSpace(channel.GetSetting().TaskPluginKey) == "" {
			return nil, fmt.Errorf("task plugin binding is required")
		}
		input, err := channel.BuildImageChannelRevision("task-plugin/v1")
		if err != nil {
			return nil, err
		}
		return &input, nil
	}
}

// mergeChannelPatchIntoOrigin fills patch fields the request omitted with the
// origin values, keyed on requestData presence. The resulting object reflects
// the FINAL persisted state so validation runs against it (not the patch-zero
// view). A field present in requestData (even null/empty) is honored as the
// patch intent and NOT overridden — that is what locks the "explicit clear"
// semantics (e.g. sending base_url: null clears it). Only fields
// consumed by validateChannel or frozen into a revision are merged; other
// fields rely on GORM's zero-skip during Updates, unchanged from prior
// behavior.
func mergeChannelPatchIntoOrigin(channel *PatchChannel, origin *model.Channel, requestData map[string]any) {
	if _, ok := requestData["type"]; !ok {
		channel.Type = origin.Type
	}
	if _, ok := requestData["base_url"]; !ok {
		channel.BaseURL = origin.BaseURL
	}
	if _, ok := requestData["other"]; !ok {
		channel.Other = origin.Other
	}
	if _, ok := requestData["setting"]; !ok {
		channel.Setting = origin.Setting
	}
	if _, ok := requestData["status_code_mapping"]; !ok {
		channel.StatusCodeMapping = origin.StatusCodeMapping
	}
	if _, ok := requestData["model_mapping"]; !ok {
		channel.ModelMapping = origin.ModelMapping
	}
	if _, ok := requestData["param_override"]; !ok {
		channel.ParamOverride = origin.ParamOverride
	}
	if _, ok := requestData["header_override"]; !ok {
		channel.HeaderOverride = origin.HeaderOverride
	}
	if _, ok := requestData["openai_organization"]; !ok {
		channel.OpenAIOrganization = origin.OpenAIOrganization
	}
}

// collectNullColumns returns the DB column names the request explicitly cleared
// (key present in requestData, value resolves to nil after merge). These are the
// columns GORM struct Updates would silently skip, leaving the prior value in
// place. UpdateChannelWithImageRevision writes each to SQL NULL in-transaction.
func collectNullColumns(channel *PatchChannel, requestData map[string]any) []string {
	type field struct {
		jsonKey string
		column  string
		isNil   bool
	}
	fields := []field{
		{"setting", "setting", channel.Setting == nil},
		{"param_override", "param_override", channel.ParamOverride == nil},
		{"header_override", "header_override", channel.HeaderOverride == nil},
		{"model_mapping", "model_mapping", channel.ModelMapping == nil},
		{"status_code_mapping", "status_code_mapping", channel.StatusCodeMapping == nil},
		{"openai_organization", "openai_organization", channel.OpenAIOrganization == nil},
		{"base_url", "base_url", channel.BaseURL == nil},
	}
	cols := make([]string, 0, len(fields))
	for _, f := range fields {
		if _, ok := requestData[f.jsonKey]; ok && f.isNil {
			cols = append(cols, f.column)
		}
	}
	return cols
}
