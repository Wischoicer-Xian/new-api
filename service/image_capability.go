package service

// ImageOperation distinguishes the two image task operations a channel can
// serve. It is orthogonal to the existing constant.EndpointType: endpoint
// type expresses whether a channel speaks an image protocol at all, while
// ImageOperation separates generation from edit so they can resolve to
// different execution modes on the same channel.
type ImageOperation string

const (
	ImageOperationGeneration ImageOperation = "generation"
	ImageOperationEdit       ImageOperation = "edit"
)

// ImageExecutionMode declares how a single image is produced for one task.
// sync means the provider call returns the image inline.
type ImageExecutionMode string

const (
	ImageExecutionSync ImageExecutionMode = "sync"
)

// ImageTaskAdapterCapabilities declares the compile-time hard boundary: the
// set of execution modes an adapter actually implements for each operation.
// The adapter default is the only source of the resolved mode, which is what
// prevents guessing execution behavior from model names or response shapes at
// runtime.
type ImageTaskAdapterCapabilities interface {
	ImageTaskExecutionSupport(op ImageOperation) []ImageExecutionMode
	ImageTaskDefaultExecution(op ImageOperation) (ImageExecutionMode, bool)
}
