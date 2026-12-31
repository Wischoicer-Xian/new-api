package relay_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/relay"
	relaychannel "github.com/QuantumNous/new-api/relay/channel"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 即时账户的内部操作标识绝不能透传给上游。DoWssRequest 在 header override
// 合并后清理一次即可覆盖签名与拨号，钉住这条出口契约防止回归。
func TestDoWssRequestStripsInternalOperationHeaders(t *testing.T) {
	handshake := make(chan *http.Request, 1)
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handshake <- r
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		_ = conn.Close()
	}))
	defer server.Close()

	baseURL := strings.Replace(server.URL, "http://", "ws://", 1)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
	c.Request.Header.Set("X-Wischoicer-Operation-Id", "synthetic-op")
	c.Request.Header.Set("X-Wischoicer-Original-Request-Id", "synthetic-request")
	info := &relaycommon.RelayInfo{
		RelayMode:      relayconstant.RelayModeResponses,
		RequestURLPath: "/v1/responses",
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType:    constant.ChannelTypeOpenAI,
			ChannelBaseUrl: baseURL,
			ApiKey:         "synthetic-key",
			ChannelSetting: dto.ChannelSettings{ResponsesWebSocketEnabled: true},
		},
	}
	adaptor := relay.GetAdaptor(info.ApiType)
	require.NotNil(t, adaptor)
	adaptor.Init(info)

	conn, err := relaychannel.DoWssRequest(adaptor, c, info, nil)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	r := <-handshake
	assert.Empty(t, r.Header.Get("X-Wischoicer-Operation-Id"))
	assert.Empty(t, r.Header.Get("X-Wischoicer-Original-Request-Id"))
}
