package service

import (
	"testing"

	"github.com/QuantumNous/new-api/constant"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestImageAdapterCapabilities_OpenAIRegistered(t *testing.T) {
	caps, ok := ImageAdapterCapabilities(constant.APITypeOpenAI)
	require.True(t, ok)
	assert.Equal(t, []ImageExecutionMode{ImageExecutionSync}, caps.ImageTaskExecutionSupport(ImageOperationGeneration))
	assert.Equal(t, []ImageExecutionMode{ImageExecutionSync}, caps.ImageTaskExecutionSupport(ImageOperationEdit))
	mode, ok := caps.ImageTaskDefaultExecution(ImageOperationGeneration)
	require.True(t, ok)
	assert.Equal(t, ImageExecutionSync, mode)
	mode, ok = caps.ImageTaskDefaultExecution(ImageOperationEdit)
	require.True(t, ok)
	assert.Equal(t, ImageExecutionSync, mode)
}

func TestImageAdapterCapabilities_FailClosed(t *testing.T) {
	// Adapters that have not opted into the image task subsystem must report
	// not-image-capable so channels of these types never enter the candidate
	// pool. Asserting the closed set guards against accidentally widening it.
	cases := []struct {
		name    string
		apiType int
	}{
		{"anthropic", constant.APITypeAnthropic},
		{"gemini", constant.APITypeGemini},
		{"ali", constant.APITypeAli},
		{"zhipu", constant.APITypeZhipu},
		{"jimeng", constant.APITypeJimeng},
		{"minimax", constant.APITypeMiniMax},
		{"unregistered sentinel", constant.APITypeDummy},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, ok := ImageAdapterCapabilities(tc.apiType)
			assert.False(t, ok, "apiType %d must not be image-capable", tc.apiType)
		})
	}
}

func TestImageAdapterVersion_ImplementationLabel(t *testing.T) {
	// Version is the adapter implementation label (not an API-type alias) and
	// is only defined for registered image adapters; unregistered types get
	// (("",false)) so callers never fabricate a version.
	version, ok := ImageAdapterVersion(constant.APITypeOpenAI)
	require.True(t, ok)
	assert.Equal(t, constant.ImageAdapterVersionOpenAI, version)
	version, ok = ImageAdapterVersion(constant.APITypeAnthropic)
	require.False(t, ok)
	assert.Equal(t, "", version)
}
