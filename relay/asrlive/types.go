package asrlive

import (
	"context"
	"time"
)

// Open 是已升级连接的开启意图。身份、渠道和所有权仍由调用方核实。
type Open struct {
	OperationID, RunID, Model, Format, SingleReason string
	Epoch                                           int64
	Sources                                         []string
	SampleRate, Channels                            int
}

// Stream 标识一路原单。ThroughSample 是授权的样本末点，不含该点。
type Stream struct {
	Source, RequestID string
	ThroughSample     int64
}

// Grant 是已提交的联合许可。ExpiresAt 不随下发或建连顺延。
type Grant struct {
	GrantSeq  int64
	ExpiresAt time.Time
	Streams   []Stream
}

// Store 负责串行的主库操作。sent 只含成功写出的连续样本末点。
type Store interface {
	Open(ctx context.Context, in Open) ([]Stream, error)
	// Prepare 在分路确认后锁额度，不产生发送许可。未激活的占用由 Close 释放。
	Prepare(ctx context.Context) error
	Grant(ctx context.Context, prev int64, sent map[string]int64) (Grant, error)
	Checkpoint(ctx context.Context, sent map[string]int64) error
	BeginHour(ctx context.Context, sent map[string]int64) error
	Seal(ctx context.Context, sent map[string]int64, reason string) error
	Close(ctx context.Context, sent map[string]int64, reason string) error
}

// Meter 是一路上游原单的终态计量。Seconds 是累计秒，只有 Complete 且未超界时可结算。
type Meter struct {
	RequestID  string
	Seconds    int64
	Complete   bool
	OutOfRange bool
}

// MeteredStore 按声道接收终态计量，缺失或不可信的条目按已发送进度保守结算。
type MeteredStore interface {
	CloseMetered(ctx context.Context, sent map[string]int64, reason string, meters map[string]Meter) error
}

// Transcript 属于接收它的那条 Lane。边界以该路样本计，末点不含在内，未知时留空。
type Transcript struct {
	ItemID, Text           string
	Final                  bool
	StartSample, EndSample *int64
}

// Lane 是已准备好的单路上游。Receive 与 Send 或 Finish 可并行。
// 各操作必须遵守 ctx。Send 只在全部字节确定写出时返回 nil。
// Finish 停止供音并请求最后的结果，Receive 在正常收尾时返回 io.EOF。
// Close 必须及时解除此 Lane 上仍在等待的调用。
type Lane interface {
	Send(ctx context.Context, pcm []byte) error
	Receive(ctx context.Context) (Transcript, error)
	Finish(ctx context.Context) error
	Close() error
}

// MeteredLane 仅由能核实上游计量的实现提供。会话引擎在该路所有操作结束后取值。
type MeteredLane interface {
	Meter() Meter
}

// Dial 的 ctx 约束建连和配置确认。返回 Lane 后由会话引擎接管其生命周期。
type Dial func(ctx context.Context, source, requestID string) (Lane, error)
