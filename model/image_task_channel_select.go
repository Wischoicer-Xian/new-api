package model

import (
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
)

// ListImageCapableChannelsForGroupModel enumerates the channels registered for
// (group, model) that are enabled. The adapter capability check (whether the
// channel's API type has opted into the image task subsystem) and the frozen
// revision check are intentionally NOT applied here — they live in the service
// layer to avoid a model→service import cycle. Callers must still run the
// service-layer capability resolution on each candidate before selecting it.
//
// §7.5 forbids the image task create path from auto-switching channels (no
// Distribute retry): this function enumerates the candidate pool once and the
// caller selects a single channel, so it never re-distributes. The result
// order is not part of the contract; the service layer sorts by priority
// before picking, so a cache or DB ordering change cannot affect selection.
//
// A normalized model-name fallback mirrors IsChannelEnabledForGroupModel so an
// ability registered on the canonical spelling still resolves when the request
// carries an alias.
func ListImageCapableChannelsForGroupModel(group, model string) []*Channel {
	if group == "" || model == "" {
		return nil
	}
	if !common.MemoryCacheEnabled {
		return listImageCapableChannelsForGroupModelDB(group, model)
	}

	channelSyncLock.RLock()
	defer channelSyncLock.RUnlock()

	if group2model2channels == nil {
		return nil
	}

	out := collectEnabledChannels(group2model2channels[group][model])
	if len(out) > 0 {
		return out
	}
	normalized := ratio_setting.FormatMatchingModelName(model)
	if normalized == "" || normalized == model {
		return nil
	}
	return collectEnabledChannels(group2model2channels[group][normalized])
}

// collectEnabledChannels maps cached channel ids to channels and keeps only
// those still enabled. The cache only holds enabled channels at sync time, but
// CacheUpdateChannelStatus can flip a channel disabled in place, so the status
// gate is re-checked here. Caller must hold channelSyncLock (read lock).
func collectEnabledChannels(ids []int) []*Channel {
	if len(ids) == 0 {
		return nil
	}
	out := make([]*Channel, 0, len(ids))
	for _, id := range ids {
		ch, ok := channelsIDM[id]
		if !ok || !isEnabledChannel(ch) {
			continue
		}
		out = append(out, ch)
	}
	return out
}

// listImageCapableChannelsForGroupModelDB is the MemoryCacheEnabled=false path:
// it reads the ability table directly (exact model, then normalized fallback),
// loads the channels, and applies the same enabled gate. Used by tests
// that drive a per-test SQLite DB without the in-memory channel cache.
func listImageCapableChannelsForGroupModelDB(group, model string) []*Channel {
	ids := queryAbilityChannelIDsDB(group, model)
	if len(ids) == 0 {
		return nil
	}
	var channels []*Channel
	if err := DB.Where("id IN ?", ids).Find(&channels).Error; err != nil {
		return nil
	}
	out := make([]*Channel, 0, len(channels))
	for _, ch := range channels {
		if isEnabledChannel(ch) {
			out = append(out, ch)
		}
	}
	return out
}

// queryAbilityChannelIDsDB returns the distinct enabled ability channel ids for
// (group, model), falling back to the normalized model name. Mirrors the cache
// path's fallback so DB-driven tests resolve aliases the same way.
func queryAbilityChannelIDsDB(group, model string) []int {
	ids := pluckAbilityChannelIDsDB(group, model)
	if len(ids) > 0 {
		return ids
	}
	normalized := ratio_setting.FormatMatchingModelName(model)
	if normalized == "" || normalized == model {
		return nil
	}
	return pluckAbilityChannelIDsDB(group, normalized)
}

func pluckAbilityChannelIDsDB(group, model string) []int {
	var ids []int
	err := DB.Model(&Ability{}).
		Where(commonGroupCol+" = ? AND model = ? AND enabled = ?", group, model, true).
		Distinct("channel_id").
		Pluck("channel_id", &ids).Error
	if err != nil {
		return nil
	}
	return ids
}

// isEnabledChannel is the model-layer candidate gate: the channel is enabled.
// The adapter capability and revision checks are deferred to the service layer
// (see file doc).
func isEnabledChannel(ch *Channel) bool {
	if ch == nil || ch.Status != common.ChannelStatusEnabled {
		return false
	}
	return true
}
