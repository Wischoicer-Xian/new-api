package router

import (
	"go/ast"
	"go/parser"
	"go/token"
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
		_, id := body["requestId"].(string)
		_, streams := body["streams"].([]any)
		return id && streams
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
	group := model.ASRGroup{GroupRequestID: id, OwnerID: gateway.Policy.OwnerID, TokenID: gateway.Policy.TokenID, ProductCode: "lcqa", RunID: "run", OperationID: "op", State: "closed", Revision: 2}
	require.NoError(t, model.DB.Create(&group).Error)
	line := model.ASRStream{GroupID: group.ID, Source: "host", RequestID: "asr-" + id, State: "closed", ClosedAt: 1000}
	require.NoError(t, model.DB.Create(&line).Error)
	require.NoError(t, model.DB.Create(&model.ASRSegment{StreamID: line.ID, SegmentSeq: 1, FundingType: "wallet"}).Error)
	for _, tc := range []struct {
		path   string
		status int
		code   string
	}{
		{"receipts/" + id, 200, ""},
		{"receipts/" + id + "?cursor=1&revision=2", 200, ""},
		{"receipts/" + id + "?cursor=1&revision=3", 409, "CONFLICT"},
		{"receipts/" + id + "?bad_key=1", 400, "INVALID_ARGUMENT"},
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
		var body map[string]any
		require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &body))
		assert.True(t, validASRHTTP(rec.Code, body), tc.path)
		if tc.code != "" {
			assert.Equal(t, tc.code, body["code"])
		} else {
			assert.Equal(t, id, body["requestId"])
			assert.NotEmpty(t, body["streams"])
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
	for _, key := range []string{"success", "data", "message", "code"} {
		assert.False(t, validASRHTTP(200, map[string]any{"requestId": "1", "streams": []any{}, key: true}))
	}
	assert.False(t, validASRHTTP(200, map[string]any{"requestId": "1", "streams": []any{map[string]any{"bad_key": 1}}}))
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
