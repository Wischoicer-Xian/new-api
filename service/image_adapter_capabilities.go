package service

import (
	"github.com/QuantumNous/new-api/constant"
)

// staticImageAdapterCaps is a declarative ImageTaskAdapterCapabilities: the
// support set and per-operation defaults are fixed at registration time so the
// admin layer and the image task candidate-pool filter share one source of
// truth. An operation with no entry returns an empty support slice, which the
// resolver treats as fail closed for that operation.
type staticImageAdapterCaps struct {
	support  map[ImageOperation][]ImageExecutionMode
	defaults map[ImageOperation]ImageExecutionMode
}

func (s staticImageAdapterCaps) ImageTaskExecutionSupport(op ImageOperation) []ImageExecutionMode {
	return s.support[op]
}

func (s staticImageAdapterCaps) ImageTaskDefaultExecution(op ImageOperation) (ImageExecutionMode, bool) {
	mode, ok := s.defaults[op]
	return mode, ok
}

// imageAdapterEntry pairs an adapter's capability boundary with a stable
// implementation version label. The version identifies the adapter
// implementation (not the channel API type) so a frozen revision can detect
// that it runs against the implementation it was created under; it is bumped
// only when the adapter's image execution behavior changes incompatibly.
type imageAdapterEntry struct {
	caps    staticImageAdapterCaps
	version string
}

// imageAdapterRegistry is the closed set of channel adapters that opt into the
// image task subsystem. An apiType absent from this map is treated as not
// supporting image tasks at all: channels of that type never enter the image
// task candidate pool. This is what prevents guessing execution behavior from
// model names or response shapes at runtime.
//
// Only adapters whose image protocol is actually understood by new-api are
// registered, and each declares the hard execution boundary it implements.
var imageAdapterRegistry = map[int]imageAdapterEntry{
	// OpenAI-compatible adapter: both generation and edit are synchronous.
	constant.APITypeOpenAI: {
		caps: staticImageAdapterCaps{
			support: map[ImageOperation][]ImageExecutionMode{
				ImageOperationGeneration: {ImageExecutionSync},
				ImageOperationEdit:       {ImageExecutionSync},
			},
			defaults: map[ImageOperation]ImageExecutionMode{
				ImageOperationGeneration: ImageExecutionSync,
				ImageOperationEdit:       ImageExecutionSync,
			},
		},
		version: constant.ImageAdapterVersionOpenAI,
	},
}

// ImageAdapterCapabilities resolves the image task execution boundary for a
// channel API type. The bool is false when the adapter has not opted into the
// image task subsystem; callers must treat such channels as ineligible rather
// than guessing a default mode.
func ImageAdapterCapabilities(apiType int) (ImageTaskAdapterCapabilities, bool) {
	entry, ok := imageAdapterRegistry[apiType]
	if !ok {
		return nil, false
	}
	return entry.caps, true
}

// ImageAdapterVersion returns the stable implementation version label for the
// adapter serving apiType, frozen into channel revisions so a frozen image task
// can detect whether it runs against the adapter implementation it was created
// under. The bool is false for adapters that have not opted into the image task
// subsystem; callers must not fabricate a version for unregistered types.
func ImageAdapterVersion(apiType int) (string, bool) {
	entry, ok := imageAdapterRegistry[apiType]
	if !ok {
		return "", false
	}
	return entry.version, true
}
