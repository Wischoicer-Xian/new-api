package common

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseWischoicerAttribution_HappyPath(t *testing.T) {
	h := http.Header{}
	h.Set(HeaderWischoicerSourceService, "content-workstation")
	h.Set(HeaderWischoicerInternalFunction, "true")
	h.Set(HeaderWischoicerFeatureCode, "merch_video_clone")
	h.Set(HeaderWischoicerFeatureName, "爆款复刻中心 - 视频爆款复刻")
	h.Set(HeaderWischoicerOperationCode, "merch_video_clone.step2.reference_sheet.generate")
	h.Set(HeaderWischoicerBizTaskID, "019f-task")
	h.Set(HeaderWischoicerAppUserID, "019f-user")
	h.Set(HeaderWischoicerAccountID, "019f-acct")

	a := ParseWischoicerAttribution(h)
	require.NotNil(t, a)
	assert.True(t, a.IsAttributed())
	assert.True(t, a.IsKnownFeature())
	assert.Equal(t, WischoicerSchemaVersion, a.SchemaVersion)
	// account_id 归一化：两者都传时优先 account_id。
	assert.Equal(t, "019f-acct", a.AccountID)
	assert.Equal(t, "019f-user", a.AppUserID)
}

func TestParseWischoicerAttribution_MissingAccountIDDoesNotFallBack(t *testing.T) {
	// 缺企业头时纯函数不再把 app_user_id 当成企业 ID：登录身份可能是成员，
	// 回退只能由 model.ResolveWischoicerAttribution 在确认付费 Key 属主是托管主账号后完成。
	h := http.Header{}
	h.Set(HeaderWischoicerSourceService, "content-workstation")
	h.Set(HeaderWischoicerInternalFunction, "true")
	h.Set(HeaderWischoicerBizTaskID, "019f-task")
	h.Set(HeaderWischoicerAppUserID, "019f-user")

	a := ParseWischoicerAttribution(h)
	require.NotNil(t, a)
	assert.Equal(t, "019f-user", a.AppUserID, "the operator is kept as-is")
	assert.Empty(t, a.AccountID, "effective_account_id must not fall back to app_user_id")
	assert.False(t, a.IsAttributed(), "an attribution without an enterprise id is not ready to persist")
}

func TestParseWischoicerAttribution_EnterpriseHeaderWinsOverOperator(t *testing.T) {
	// 纯企业模型：两头都在且不相等时，企业 ID 取企业头，app_user_id 保留操作者（成员发起）。
	// 全空白的企业头等同缺失。
	for _, tc := range []struct {
		name        string
		accountID   string
		wantAccount string
		attributed  bool
	}{
		{"enterprise differs from operator", "ent-0000000000000001", "ent-0000000000000001", true},
		{"enterprise equals operator", "019f-user", "019f-user", true},
		{"blank enterprise counts as missing", "   ", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := http.Header{}
			h.Set(HeaderWischoicerSourceService, "content-workstation")
			h.Set(HeaderWischoicerInternalFunction, "true")
			h.Set(HeaderWischoicerBizTaskID, "019f-task")
			h.Set(HeaderWischoicerAppUserID, "019f-user")
			if tc.accountID != "" {
				h.Set(HeaderWischoicerAccountID, tc.accountID)
			}

			a := ParseWischoicerAttribution(h)
			require.NotNil(t, a)
			assert.Equal(t, tc.wantAccount, a.AccountID)
			assert.Equal(t, "019f-user", a.AppUserID)
			assert.Equal(t, tc.attributed, a.IsAttributed())
		})
	}
}

func TestParseWischoicerAttribution_RejectsNonAttributed(t *testing.T) {
	cases := []struct {
		name string
		h    http.Header
	}{
		{"missing source service", func() http.Header {
			h := http.Header{}
			h.Set(HeaderWischoicerInternalFunction, "true")
			return h
		}()},
		{"wrong source service", func() http.Header {
			h := http.Header{}
			h.Set(HeaderWischoicerSourceService, "some-other-service")
			h.Set(HeaderWischoicerInternalFunction, "true")
			return h
		}()},
		{"internal_function false", func() http.Header {
			h := http.Header{}
			h.Set(HeaderWischoicerSourceService, "content-workstation")
			h.Set(HeaderWischoicerInternalFunction, "false")
			return h
		}()},
		{"internal_function missing", func() http.Header {
			h := http.Header{}
			h.Set(HeaderWischoicerSourceService, "content-workstation")
			return h
		}()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// 普通用户 API Key 调用绝不能误入归因统计。
			assert.Nil(t, ParseWischoicerAttribution(tc.h))
		})
	}
}

func TestParseWischoicerAttribution_RejectsMissingRequiredKeys(t *testing.T) {
	// RFC §2.1 必填键 biz_task_id / app_user_id：缺任一即不落库、不当有效归因，
	// 避免空 biz_task_id 把同 feature 脏日志折成空任务、effective_account_id 归一化失效。
	cases := []struct {
		name    string
		setTask bool
		setUser bool
	}{
		{"missing biz_task_id", false, true},
		{"missing app_user_id", true, false},
		{"missing both", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := http.Header{}
			h.Set(HeaderWischoicerSourceService, "content-workstation")
			h.Set(HeaderWischoicerInternalFunction, "true")
			h.Set(HeaderWischoicerFeatureCode, "image_creation")
			if tc.setTask {
				h.Set(HeaderWischoicerBizTaskID, "task-1")
			}
			if tc.setUser {
				h.Set(HeaderWischoicerAppUserID, "u-1")
			}
			assert.Nil(t, ParseWischoicerAttribution(h), "missing required key must not be treated as valid attribution")
		})
	}
}

func TestWischoicerAttributionFromMap_RejectsMissingRequiredKeys(t *testing.T) {
	// 聚合层防御性二次校验：与 Parse 对称，剔除已落库的 partial rollout 脏数据。
	base := map[string]interface{}{
		"schema_version":    1,
		"source_service":    "content-workstation",
		"internal_function": true,
		"feature_code":      "image_creation",
	}
	with := func(k, v string) map[string]interface{} {
		m := map[string]interface{}{}
		for k, v := range base {
			m[k] = v
		}
		m[k] = v
		return m
	}
	assert.Nil(t, WischoicerAttributionFromMap(with("app_user_id", "u-1")), "missing biz_task_id")
	assert.Nil(t, WischoicerAttributionFromMap(with("biz_task_id", "t-1")), "missing app_user_id")

	both := with("biz_task_id", "t-1")
	both["app_user_id"] = "u-1"
	require.NotNil(t, WischoicerAttributionFromMap(both), "both required keys present → valid")
}

func TestParseWischoicerAttribution_InternalFunctionCaseInsensitive(t *testing.T) {
	h := http.Header{}
	h.Set(HeaderWischoicerSourceService, "content-workstation")
	h.Set(HeaderWischoicerInternalFunction, "TRUE")
	h.Set(HeaderWischoicerBizTaskID, "task")
	h.Set(HeaderWischoicerAppUserID, "u")
	assert.NotNil(t, ParseWischoicerAttribution(h))
}

func TestWischoicerIsKnownFeatureCode(t *testing.T) {
	assert.True(t, WischoicerIsKnownFeatureCode("reference_copy"))
	assert.True(t, WischoicerIsKnownFeatureCode("merch_video_clone"))
	assert.True(t, WischoicerIsKnownFeatureCode("image_creation"))
	assert.True(t, WischoicerIsKnownFeatureCode("copywriting_creation")) // 预留枚举仍算已知
	assert.True(t, WischoicerIsKnownFeatureCode("video_creation"))
	assert.False(t, WischoicerIsKnownFeatureCode(""))
	assert.False(t, WischoicerIsKnownFeatureCode("unknown_feature"))
}

func TestWischoicerAttribution_IsKnownFeature_UnknownGoesUncategorized(t *testing.T) {
	// feature_code 缺失/未知但归因有效 → uncategorized，不能误归到任何 feature。
	h := http.Header{}
	h.Set(HeaderWischoicerSourceService, "content-workstation")
	h.Set(HeaderWischoicerInternalFunction, "true")
	h.Set(HeaderWischoicerBizTaskID, "task")
	h.Set(HeaderWischoicerAppUserID, "u")
	h.Set(HeaderWischoicerAccountID, "acct")
	// 故意不设 feature_code
	a := ParseWischoicerAttribution(h)
	require.NotNil(t, a)
	assert.True(t, a.IsAttributed())
	assert.False(t, a.IsKnownFeature(), "missing feature_code must be uncategorized")
}

func TestNormalizeWischoicerAppUserID(t *testing.T) {
	// 同一 ID 的两种写法必须归一到相同的比较值：CW 把 16-hex 网关 user_id
	// 补零成 UUID，new-api 的托管 cloud_id 保持 16-hex。
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"16-hex cloud id", "0123456789abcdef", "0123456789abcdef"},
		{"uppercase 16-hex", "ABCDEF123456789A", "abcdef123456789a"},
		{"hyphenated padded uuid", "01234567-89AB-CDEF-0000-000000000000", "0123456789abcdef"},
		{"bare padded uuid", "0123456789ABCDEF0000000000000000", "0123456789abcdef"},
		{"braced padded uuid", "{01234567-89ab-cdef-0000-000000000000}", "0123456789abcdef"},
		{"32-hex with non-zero suffix stays", "0123456789abcdef0000000000000001", "0123456789abcdef0000000000000001"},
		{"real uuid stays", "550e8400-e29b-41d4-a716-446655440000", "550e8400e29b41d4a716446655440000"},
		{"non-hex zero-suffix is not truncated", "zzzzzzzzzzzzzzzz0000000000000000", "zzzzzzzzzzzzzzzz0000000000000000"},
		{"invalid characters", "abdef1234567member", "abdef1234567member"},
		{"empty", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, NormalizeWischoicerAppUserID(tc.in))
		})
	}
}

func TestWischoicerAttribution_ToOtherMap_Contract(t *testing.T) {
	h := http.Header{}
	h.Set(HeaderWischoicerSourceService, "content-workstation")
	h.Set(HeaderWischoicerInternalFunction, "true")
	h.Set(HeaderWischoicerFeatureCode, "image_creation")
	h.Set(HeaderWischoicerOperationCode, "image_creation.edit")
	h.Set(HeaderWischoicerBizTaskID, "task-1")
	h.Set(HeaderWischoicerAppUserID, "u-1")
	h.Set(HeaderWischoicerAccountID, "acct-1")
	a := ParseWischoicerAttribution(h)
	require.NotNil(t, a)

	m := a.ToOtherMap(WischoicerStageRequest)
	assert.Equal(t, "content-workstation", m["source_service"])
	assert.Equal(t, true, m["internal_function"])
	assert.Equal(t, "image_creation", m["feature_code"])
	assert.Equal(t, "image_creation.edit", m["operation_code"])
	assert.Equal(t, "task-1", m["biz_task_id"])
	assert.Equal(t, WischoicerSchemaVersion, m["schema_version"])
	assert.Equal(t, WischoicerStageRequest, m["billing_stage"])
	// account_id 落库值：企业头与操作者各写各的，不互相顶替。
	assert.Equal(t, "acct-1", m["account_id"])
	assert.Equal(t, "u-1", m["app_user_id"])

	// billing_stage 非法时不写入。
	m2 := a.ToOtherMap("bogus")
	_, has := m2["billing_stage"]
	assert.False(t, has)

	// WIS-1080：product_code 只由服务端派生后写入——没有请求头来源，上游自报一律忽略。
	h.Set("X-Wischoicer-Product-Code", "ws")
	assert.Empty(t, ParseWischoicerAttribution(h).ProductCode,
		"product_code is server-derived only; no header ever provides it")

	// 企业归因省略 product_code；个人 ws 归因写入，并与 FromMap 互逆。
	a.ProductCode = ""
	m3 := a.ToOtherMap(WischoicerStageRequest)
	_, hasProduct := m3["product_code"]
	assert.False(t, hasProduct, "enterprise attribution omits product_code for schema v1 compatibility")
	a.ProductCode = "ws"
	m4 := a.ToOtherMap(WischoicerStageRequest)
	assert.Equal(t, "ws", m4["product_code"])
	back := WischoicerAttributionFromMap(m4)
	require.NotNil(t, back)
	assert.Equal(t, "ws", back.ProductCode)
}
