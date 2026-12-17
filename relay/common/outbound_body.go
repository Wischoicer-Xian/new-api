package common

import (
	"bytes"
	"io"

	"github.com/QuantumNous/new-api/common"
)

// NewOutboundJSONBody wraps the already-marshaled upstream request body into a
// BodyStorage. When disk cache is enabled and the payload exceeds the configured
// threshold, the data is written to a temp file and the original []byte can be
// GC'd, significantly reducing the heap residency while waiting for the
// upstream provider to respond (the dominant cost for large base64 payloads).
//
// In memory mode the underlying memoryStorage reuses the same backing array,
// so this is equivalent to bytes.NewReader(data) in terms of memory usage.
//
// The caller MUST invoke closer.Close() once the upstream call has finished
// (typically via defer) to release the disk file / memory accounting.
//
// The returned body reads through its own cursor and exposes its size and
// replay capability. Request construction uses that metadata to populate
// ContentLength and GetBody. Closing the body, as the transport does, releases
// only its cursor; the caller retains ownership of the underlying storage
// through the separately returned closer.
func NewOutboundJSONBody(data []byte) (body common.ReplayableBody, closer io.Closer, err error) {
	storage, err := common.CreateBodyStorage(data)
	if err != nil {
		return nil, nil, err
	}
	return common.NewReplayableBodyReader(storage), storage, nil
}

// staticReplayableBody 是一次请求内的改写体：不需要 BodyStorage 的磁盘 / 内存记账，
// 生命周期与出站请求一致，读完后由调用方丢弃。
type staticReplayableBody struct {
	data   []byte
	reader *bytes.Reader
}

// NewStaticReplayableBody 把内存里改写好的请求体包成可回放的出站体。
func NewStaticReplayableBody(data []byte) common.ReplayableBody {
	return &staticReplayableBody{data: data, reader: bytes.NewReader(data)}
}

func (b *staticReplayableBody) Read(p []byte) (int, error) { return b.reader.Read(p) }

func (b *staticReplayableBody) Size() int64 { return int64(len(b.data)) }

func (b *staticReplayableBody) NewReader() (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(b.data)), nil
}
