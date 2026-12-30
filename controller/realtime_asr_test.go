package controller

import (
	"testing"

	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/asrlive"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAuthorizedASRCloseMeteredMarksFailedAttempt(t *testing.T) {
	db := model.DB
	model.DB = nil
	t.Cleanup(func() { model.DB = db })

	store := &authorizedASR{ASRStore: &model.ASRStore{}}
	err := store.CloseMetered(t.Context(), map[string]int64{"host": 16000}, "CLIENT_STOPPED", map[string]asrlive.Meter{
		"host": {RequestID: "id-host", Seconds: 1, Complete: true},
	})
	require.ErrorIs(t, err, model.ErrASRUnavailable)
	assert.True(t, store.closeAttempted)
}
