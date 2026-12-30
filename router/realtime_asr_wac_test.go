package router

import (
	"go/ast"
	"go/parser"
	"go/token"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 只检查独立转写监听器。通用实时入口、供应商协议及存量字段不参与。
var (
	asrResourceName  = regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`)
	asrFieldName     = regexp.MustCompile(`^[a-z][a-z0-9]*([A-Z][a-z0-9]+)*$`)
	asrErrorName     = regexp.MustCompile(`^[A-Z][A-Z0-9_]{2,}$`)
	asrBadInitialism = regexp.MustCompile(`(Id|Api|Asr|Json|Http|Https|Sql|Db|Url|Utc|Pcm|Uuid|Tls|Tcp|Udp|Ip)([A-Z0-9]|$)`)
)

func validASRResource(path string) bool {
	if !strings.HasPrefix(path, "/internal/") {
		return false
	}
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	if len(parts) < 3 || parts[0] != "internal" || parts[1] != "realtime-asr" {
		return false
	}
	for i, part := range parts {
		if strings.HasPrefix(part, ":") {
			if i != len(parts)-1 || !asrFieldName.MatchString(part[1:]) {
				return false
			}
		} else if !asrResourceName.MatchString(part) {
			return false
		}
	}
	return parts[2] == "sessions" && len(parts) == 3 || parts[2] == "receipts" && len(parts) == 4 && parts[3] == ":requestId"
}

func validASRFields(value any) bool {
	switch v := value.(type) {
	case map[string]any:
		for key, item := range v {
			if !asrFieldName.MatchString(key) || !validASRFields(item) {
				return false
			}
		}
	case []any:
		for _, item := range v {
			if !validASRFields(item) {
				return false
			}
		}
	}
	return true
}

// 按 HTTP 响应的 JSON 类型校验，防止零秒和 false 被省略后由 Go 零值掩盖。
func validASRBilling(stream map[string]any, final bool) bool {
	seconds, secondsOK := stream["billedSeconds"].(float64)
	rate, rateOK := stream["quotaPerSecond"].(float64)
	review, reviewOK := stream["needsReview"].(bool)
	if !secondsOK || seconds < 0 || seconds >= 1<<63 || math.Trunc(seconds) != seconds ||
		!rateOK || rate <= 0 || rate >= 1<<63 || math.Trunc(rate) != rate || !reviewOK {
		return false
	}
	basis, exists := stream["billingBasis"]
	if !exists || basis == "" {
		return !final
	}
	switch basis {
	case "provider_duration":
		return seconds > 0 && !review
	case "sent_upper_bound":
		return seconds > 0 && review && stream["pending"] == float64(0)
	case "zero_frames":
		return seconds == 0
	case "review_hold":
		pending, _ := stream["pending"].(float64)
		return !final && review && pending > 0
	}
	return false
}

func validASRHTTP(status int, body map[string]any) bool {
	if !validASRFields(body) {
		return false
	}
	if status == http.StatusOK {
		for _, key := range []string{"success", "data", "code", "message"} {
			if _, ok := body[key]; ok {
				return false
			}
		}
		id, _ := body["requestId"].(string)
		final, ok := body["final"].(bool)
		streams, hasStreams := body["streams"].([]any)
		if id == "" || !ok || !hasStreams {
			return false
		}
		for _, item := range streams {
			stream, ok := item.(map[string]any)
			if !ok || !validASRBilling(stream, final) {
				return false
			}
		}
		return true
	}
	code, _ := body["code"].(string)
	msg, _ := body["message"].(string)
	return status >= 400 && status < 600 && len(body) == 2 && asrErrorName.MatchString(code) && strings.TrimSpace(msg) != ""
}

func TestWACRealtimeASRChecksRegisteredRoutesAndWireResponses(t *testing.T) {
	raw, err := os.ReadFile("../wac-exceptions.json")
	require.NoError(t, err)
	// 新接口无存量例外。将来其他模块登记的例外不影响本组检查。
	var exceptions []struct {
		Endpoint string `json:"endpoint"`
	}
	require.NoError(t, common.Unmarshal(raw, &exceptions))
	require.NotNil(t, exceptions)
	for _, entry := range exceptions {
		assert.NotContains(t, entry.Endpoint, "/internal/realtime-asr/")
	}
	gateway, headers := seedASRTestGateway(t, 1100, "https://127.0.0.1:32101")
	common.BatchUpdateEnabled = true
	r := gin.New()
	r.Use(middleware.RequestId())
	registerASR(r, gateway)
	var names []string
	for _, route := range r.Routes() {
		assert.True(t, validASRResource(route.Path), route.Path)
		names = append(names, route.Method+" "+route.Path)
	}
	assert.ElementsMatch(t, []string{"GET /internal/realtime-asr/sessions", "GET /internal/realtime-asr/receipts/:requestId"}, names)
	id := common.NewRequestId()
	group := model.ASRGroup{GroupRequestID: id, OwnerID: gateway.Policy.OwnerID, TokenID: gateway.Policy.TokenID, ProductCode: gateway.Policy.ProductCode, RunID: "run", OperationID: "op", State: "closed", Revision: 2}
	require.NoError(t, model.DB.Create(&group).Error)
	line := model.ASRStream{
		GroupID: group.ID, Source: "host", RequestID: "asr-" + id, State: "closed", ClosedAt: 1000,
		AuthorizedEnd: 80000, Reserved: 550, Released: 550, BillingBasis: "zero_frames", QuotaPerSecond: gateway.QuotaPerSecond,
	}
	require.NoError(t, model.DB.Create(&line).Error)
	require.NoError(t, model.DB.Create(&model.ASRSegment{
		StreamID: line.ID, SegmentSeq: 1, FundingType: "wallet", State: "closed", SettledAt: line.ClosedAt,
		AuthorizedEnd: line.AuthorizedEnd, Reserved: line.Reserved, Released: line.Released,
	}).Error)
	for _, tc := range []struct {
		path   string
		status int
		code   string
	}{
		{"receipts/" + id, 200, ""},
		{"receipts/" + line.RequestID, 200, ""},
		{"receipts/" + id + "?cursor=1&revision=2", 200, ""},
		{"receipts/" + id + "?cursor=1&revision=3", 409, "CONFLICT"},
		{"receipts/" + id + "?bad_key=1", 400, "INVALID_ARGUMENT"},
		{"receipts/" + id + "?cursor=1&revision=2&billedSeconds=0", 400, "INVALID_ARGUMENT"},
		{"receipts/missing", 404, "NOT_FOUND"},
		// 带凭证但未升级。建流前应直接返回带状态码的 JSON。
		{"sessions?model=" + qaASRModel, 400, "INVALID_ARGUMENT"},
	} {
		req := httptest.NewRequest(http.MethodGet, "/internal/realtime-asr/"+tc.path, nil)
		req.RemoteAddr = "127.0.0.1:3456"
		req.Header = headers.Clone()
		if !strings.Contains(tc.path, "bad_key") {
			for k := range req.URL.Query() {
				assert.True(t, asrFieldName.MatchString(k), k)
			}
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		require.Equal(t, tc.status, rec.Code, tc.path)
		assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
		var body map[string]any
		require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &body))
		require.True(t, validASRHTTP(rec.Code, body), tc.path)
		if tc.code != "" {
			assert.Equal(t, tc.code, body["code"])
		} else {
			assert.Equal(t, strings.TrimPrefix(req.URL.Path, "/internal/realtime-asr/receipts/"), body["requestId"])
			assert.Equal(t, id, body["groupRequestId"])
			assert.Equal(t, true, body["final"])
			streams := body["streams"].([]any)
			require.Len(t, streams, 1)
			stream := streams[0].(map[string]any)
			assert.Equal(t, line.RequestID, stream["requestId"])
			assert.Equal(t, "zero_frames", stream["billingBasis"])
			assert.Equal(t, float64(0), stream["billedSeconds"])
			assert.Equal(t, float64(110), stream["quotaPerSecond"])
			assert.Equal(t, false, stream["needsReview"])
			if !strings.Contains(tc.path, "?") {
				assert.NotEmpty(t, body["segments"])
			}
		}
	}
	// 关闭新增后，耗尽的原凭证仍有读权限。串产品的组号则不能查询。
	require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", gateway.Policy.TokenID).
		Updates(map[string]any{"remain_quota": 0, "status": common.TokenStatusExhausted}).Error)
	wrongProduct := model.ASRGroup{
		GroupRequestID: common.NewRequestId(), OwnerID: group.OwnerID, TokenID: group.TokenID,
		ProductCode: "other", RunID: "other-run", OperationID: "other-op", State: "closed", Revision: 1,
	}
	require.NoError(t, model.DB.Create(&wrongProduct).Error)
	gateway.Sessions = false
	readOnly := gin.New()
	registerASR(readOnly, gateway)
	for _, tc := range []struct {
		path   string
		status int
	}{
		{"receipts/" + id, http.StatusOK},
		{"receipts/" + wrongProduct.GroupRequestID, http.StatusNotFound},
		{"sessions?model=" + qaASRModel, http.StatusNotFound},
	} {
		req := httptest.NewRequest(http.MethodGet, "/internal/realtime-asr/"+tc.path, nil)
		req.RemoteAddr = "127.0.0.1:3456"
		req.Header = headers.Clone()
		rec := httptest.NewRecorder()
		readOnly.ServeHTTP(rec, req)
		assert.Equal(t, tc.status, rec.Code)
		var body map[string]any
		require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &body))
		assert.True(t, validASRHTTP(rec.Code, body), tc.path)
	}
}

func TestWACRealtimeASRRejectsInvalidContractSamples(t *testing.T) {
	for _, p := range []string{"receiptList", "list-receipts", "sessions/start", "receipts/:request_id", "receipts/:requestID"} {
		assert.False(t, validASRResource("/internal/realtime-asr/"+p), p)
	}
	for _, raw := range []string{"request_id=1", "RequestId=1"} {
		q, err := url.ParseQuery(raw)
		require.NoError(t, err)
		for name := range q {
			assert.False(t, asrFieldName.MatchString(name))
		}
	}
	stream := map[string]any{
		"billingBasis": "provider_duration", "billedSeconds": float64(1),
		"quotaPerSecond": float64(110), "needsReview": false, "pending": float64(0),
	}
	body := map[string]any{"requestId": "1", "final": true, "streams": []any{stream}}
	require.True(t, validASRHTTP(200, body))
	for _, key := range []string{"success", "data", "message", "code"} {
		body[key] = true
		assert.False(t, validASRHTTP(200, body), key)
		delete(body, key)
	}
	stream["bad_key"] = 1
	assert.False(t, validASRHTTP(200, body))
	delete(stream, "bad_key")
	for _, tc := range []struct {
		key     string
		invalid any
	}{
		{"billingBasis", "timestamp"},
		{"billedSeconds", 0.5},
		{"billedSeconds", float64(-1)},
		{"quotaPerSecond", "110"},
		{"needsReview", "false"},
	} {
		original := stream[tc.key]
		delete(stream, tc.key)
		assert.False(t, validASRHTTP(200, body), tc.key)
		stream[tc.key] = tc.invalid
		assert.False(t, validASRHTTP(200, body), tc.key)
		stream[tc.key] = original
	}
	// 正常封口后的高报按实发上界结清。只有崩溃尾段无法确认时才有冻结差额。
	stream["billingBasis"], stream["needsReview"], stream["billedSeconds"] = "sent_upper_bound", true, float64(2)
	assert.True(t, validASRHTTP(200, body))
	stream["pending"] = float64(110)
	assert.False(t, validASRHTTP(200, body))
	stream["billingBasis"] = "review_hold"
	assert.False(t, validASRHTTP(200, body))
	body["final"] = false
	assert.True(t, validASRHTTP(200, body))
	stream["pending"] = float64(0)
	assert.False(t, validASRHTTP(200, body))
	delete(stream, "billingBasis")
	stream["billedSeconds"], stream["needsReview"] = float64(0), false
	assert.True(t, validASRHTTP(200, body))
	assert.False(t, validASRHTTP(404, map[string]any{"code": "not_found", "message": "missing"}))
	assert.False(t, validASRHTTP(403, map[string]any{"code": "FORBIDDEN", "message": "denied", "debug": "internal"}))
	assert.False(t, validASRHTTP(200, map[string]any{"code": "INVALID_ARGUMENT", "message": "invalid"}))
}

// 对新增转写文件自己的声明做缩写检查，排除旧结构字段引用和协议字符串。
func TestWACRealtimeASRNamesPreserveInitialisms(t *testing.T) {
	assert.True(t, asrBadInitialism.MatchString("requestId"))
	assert.False(t, asrBadInitialism.MatchString("requestID"))
	for _, pattern := range []string{"realtime_asr*.go", "../realtime_asr*.go", "../middleware/realtime_asr*.go", "../controller/realtime_asr*.go", "../model/realtime_asr*.go", "../relay/asrlive/*.go", "../relay/asrprovider/*.go", "../i18n/asr.go"} {
		files, err := filepath.Glob(pattern)
		require.NoError(t, err)
		require.NotEmpty(t, files)
		for _, file := range files {
			if strings.HasSuffix(file, "_test.go") {
				continue
			}
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, file, nil, 0)
			require.NoError(t, err)
			ast.Inspect(f, func(n ast.Node) bool {
				id, ok := n.(*ast.Ident)
				if ok && id.Obj != nil && id.Obj.Pos() == id.Pos() && id.Name != "_" {
					assert.False(t, strings.Contains(id.Name, "_") || asrBadInitialism.MatchString(id.Name), "%s %s", fset.Position(id.Pos()), id.Name)
				}
				return true
			})
		}
	}
}
