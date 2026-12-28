package model

import (
	"fmt"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMigrateChannelTypeRenumberPostApiNebula(t *testing.T) {
	require.NoError(t, DB.AutoMigrate(&Option{}))
	require.NoError(t, DB.Where("1=1").Delete(&Channel{}).Error)
	require.NoError(t, DB.Where("1=1").Delete(&Option{}).Error)

	seed := func(id, channelType, status int) {
		t.Helper()
		require.NoError(t, DB.Create(&Channel{
			Id: id, Type: channelType, Status: status,
			Key: fmt.Sprintf("sk-%d", id), Name: fmt.Sprintf("ch-%d", id), Group: "default",
		}).Error)
	}
	// Legacy ApiNebula rows: one live, one already disabled.
	seed(1, legacyChannelTypeApiNebula, common.ChannelStatusEnabled)
	seed(2, legacyChannelTypeApiNebula, common.ChannelStatusManuallyDisabled)
	// Fork Task Plugin (62): live and disabled, both must keep their status.
	seed(3, 62, common.ChannelStatusEnabled)
	seed(4, 62, common.ChannelStatusManuallyDisabled)
	// Fork vLLM (63) and SGLang (64).
	seed(5, 63, common.ChannelStatusEnabled)
	seed(6, 64, common.ChannelStatusEnabled)

	assertChannel := func(id, wantType, wantStatus int) {
		t.Helper()
		var ch Channel
		require.NoError(t, DB.First(&ch, id).Error)
		assert.Equal(t, wantType, ch.Type, "channel %d type", id)
		assert.Equal(t, wantStatus, ch.Status, "channel %d status", id)
	}

	require.NoError(t, migrateChannelTypeRenumberPostApiNebula(DB))

	// Legacy ApiNebula rows stay on 61 and are disabled, never deleted.
	assertChannel(1, legacyChannelTypeApiNebula, common.ChannelStatusManuallyDisabled)
	assertChannel(2, legacyChannelTypeApiNebula, common.ChannelStatusManuallyDisabled)
	// Task Plugin 62 -> 61, status preserved.
	assertChannel(3, constant.ChannelTypeTaskPlugin, common.ChannelStatusEnabled)
	assertChannel(4, constant.ChannelTypeTaskPlugin, common.ChannelStatusManuallyDisabled)
	// vLLM 63 -> 62, SGLang 64 -> 63.
	assertChannel(5, constant.ChannelTypeVLLM, common.ChannelStatusEnabled)
	assertChannel(6, constant.ChannelTypeSGLang, common.ChannelStatusEnabled)

	var marker Option
	require.NoError(t, DB.First(&marker, Option{Key: channelTypeRenumberMarker}).Error)
	assert.Equal(t, "1", marker.Value)

	// A second run must be a no-op: the marker stops the chain from shifting
	// Task Plugin 61 again (it would otherwise land on the retired ApiNebula slot).
	require.NoError(t, migrateChannelTypeRenumberPostApiNebula(DB))
	assertChannel(3, constant.ChannelTypeTaskPlugin, common.ChannelStatusEnabled)
	assertChannel(5, constant.ChannelTypeVLLM, common.ChannelStatusEnabled)
	assertChannel(6, constant.ChannelTypeSGLang, common.ChannelStatusEnabled)
}
