package asrprovider

import (
	"errors"
	"io"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relay/asrlive"
)

const (
	pendingDuration int64 = -1
	maxMeterItems         = 8192
)

type durationUsage struct {
	seconds    int64
	valid      bool
	outOfRange bool
}

func readDurationUsage(data []byte) durationUsage {
	var fields, usage map[string]common.RawMessage
	if common.Unmarshal(data, &fields) != nil || common.Unmarshal(fields["usage"], &usage) != nil {
		return durationUsage{}
	}
	raw := string(usage["duration"])
	digits, negative := strings.CutPrefix(raw, "-")
	if digits == "" {
		return durationUsage{}
	}
	for i := range len(digits) {
		if digits[i] < '0' || digits[i] > '9' {
			return durationUsage{}
		}
	}
	seconds, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return durationUsage{outOfRange: !negative && errors.Is(err, strconv.ErrRange)}
	}
	if seconds < 0 || common.AssertJSONObjectNoDuplicateKeys(data) != nil {
		return durationUsage{}
	}
	return durationUsage{seconds: seconds, valid: true}
}

// 百炼定稿给出该连接的累计整秒。语音时间戳仅用于显示转写边界。
// 每路保留自己的 item 历史。超过容量转保守结算，保留旧条目才能识别重放和缺尾。
type cumulativeUsage struct {
	items      map[string]int64
	seconds    int64
	invalid    bool
	outOfRange bool
}

func (m *cumulativeUsage) observe(id string) {
	if m.invalid {
		return
	}
	if _, seen := m.items[id]; seen {
		return
	}
	if !validOpaqueID(id) || len(m.items) >= maxMeterItems {
		m.invalid = true
		m.items = nil
		return
	}
	if m.items == nil {
		m.items = make(map[string]int64)
	}
	m.items[id] = pendingDuration
}

func (m *cumulativeUsage) observeCreatedItem(raw common.RawMessage) {
	var item *struct {
		ID      string `json:"id"`
		Content []struct {
			Type string `json:"type"`
		} `json:"content"`
	}
	if m.invalid {
		return
	}
	if common.Unmarshal(raw, &item) != nil || item == nil {
		m.invalid = true
		return
	}
	for _, content := range item.Content {
		if content.Type == "input_audio" {
			m.observe(item.ID)
			return
		}
	}
}

func (m *cumulativeUsage) final(id string, usage durationUsage) {
	m.outOfRange = m.outOfRange || usage.outOfRange
	if !usage.valid {
		m.invalid = true
		return
	}
	prev := m.seconds
	m.seconds = max(prev, usage.seconds)
	m.observe(id)
	if m.invalid {
		return
	}
	if seen := m.items[id]; seen != pendingDuration {
		m.invalid = seen != usage.seconds
		return
	}
	if usage.seconds < prev {
		m.invalid = true
		return
	}
	m.items[id] = usage.seconds
}

func (l *lane) Meter() asrlive.Meter {
	meter := asrlive.Meter{RequestID: l.requestID, Seconds: l.usage.seconds, OutOfRange: l.usage.outOfRange}
	select {
	case <-l.done:
		// 只有收到 session.finished 才会以 EOF 关流。普通 WebSocket 关闭不算确认。
		if l.reason != io.EOF || !l.finishWritten || l.usage.invalid || len(l.usage.items) == 0 {
			return meter
		}
	default:
		return meter
	}
	for _, seconds := range l.usage.items {
		if seconds == pendingDuration {
			return meter
		}
	}
	meter.Complete = true
	return meter
}
