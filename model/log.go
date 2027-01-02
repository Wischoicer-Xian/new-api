package model

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/types"

	"github.com/gin-gonic/gin"

	"gorm.io/gorm"
)

func applyExplicitLogTextFilter(tx *gorm.DB, column string, value string) (*gorm.DB, error) {
	if value == "" {
		return tx, nil
	}
	if strings.Contains(value, "%") {
		condition, pattern, err := buildLogLikeCondition(column, value)
		if err != nil {
			return nil, err
		}
		return tx.Where(condition, pattern), nil
	}
	return tx.Where(column+" = ?", value), nil
}

func buildLogLikeCondition(column string, value string) (string, string, error) {
	if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		pattern, err := sanitizeClickHouseLikePattern(value)
		if err != nil {
			return "", "", err
		}
		return column + " LIKE ?", pattern, nil
	}

	pattern, err := sanitizeLikePattern(value)
	if err != nil {
		return "", "", err
	}
	return column + " LIKE ? ESCAPE '!'", pattern, nil
}

func sanitizeClickHouseLikePattern(input string) (string, error) {
	input = strings.ReplaceAll(input, `\`, `\\`)
	input = strings.ReplaceAll(input, `_`, `\_`)

	if err := validateLikePattern(input); err != nil {
		return "", err
	}
	return input, nil
}

type Log struct {
	Id                int    `json:"id" gorm:"index:idx_created_at_id,priority:2;index:idx_user_id_id,priority:2"`
	UserId            int    `json:"user_id" gorm:"index;index:idx_user_id_id,priority:1"`
	CreatedAt         int64  `json:"created_at" gorm:"bigint;index:idx_created_at_id,priority:1;index:idx_created_at_type;index:idx_logs_token_id_created_at,priority:2"`
	Type              int    `json:"type" gorm:"index:idx_created_at_type"`
	Content           string `json:"content"`
	Username          string `json:"username" gorm:"index;index:index_username_model_name,priority:2;default:''"`
	TokenName         string `json:"token_name" gorm:"index;default:''"`
	ModelName         string `json:"model_name" gorm:"index;index:index_username_model_name,priority:1;default:''"`
	Quota             int    `json:"quota" gorm:"default:0"`
	PromptTokens      int    `json:"prompt_tokens" gorm:"default:0"`
	CompletionTokens  int    `json:"completion_tokens" gorm:"default:0"`
	UseTime           int    `json:"use_time" gorm:"default:0"`
	IsStream          bool   `json:"is_stream"`
	ChannelId         int    `json:"channel" gorm:"index"`
	ChannelName       string `json:"channel_name" gorm:"->"`
	TokenId           int    `json:"token_id" gorm:"default:0;index;index:idx_logs_token_id_created_at,priority:1"`
	Group             string `json:"group" gorm:"index"`
	Ip                string `json:"ip" gorm:"index;default:''"`
	RequestId         string `json:"request_id,omitempty" gorm:"type:varchar(64);index:idx_logs_request_id;default:''"`
	UpstreamRequestId string `json:"upstream_request_id,omitempty" gorm:"type:varchar(128);index:idx_logs_upstream_request_id;default:''"`
	Other             string `json:"other"`
}

// don't use iota, avoid change log type value
const (
	LogTypeUnknown = 0
	LogTypeTopup   = 1
	LogTypeConsume = 2
	LogTypeManage  = 3
	LogTypeSystem  = 4
	LogTypeError   = 5
	LogTypeRefund  = 6
	LogTypeLogin   = 7
)

func ensureLogRequestId(log *Log) {
	if log != nil && log.RequestId == "" {
		log.RequestId = common.NewRequestId()
	}
}

func createLog(log *Log) error {
	ensureLogRequestId(log)
	return LOG_DB.Create(log).Error
}

func clickHouseLogOrder(prefix string) string {
	return prefix + "created_at desc, " + prefix + "request_id desc"
}

func assignDisplayLogIds(logs []*Log, startIdx int) {
	for i := range logs {
		logs[i].Id = startIdx + i + 1
	}
}

func formatUserLogs(logs []*Log, startIdx int) {
	for i := range logs {
		logs[i].ChannelName = ""
		logs[i].formatForViewer(logOtherVisibilityUser)
	}
	assignDisplayLogIds(logs, startIdx)
}

// getHiddenSystemTokenIdsForUser returns the ids of the given user's hidden
// system tokens (知言云策系统 key), INCLUDING soft-deleted ones. User-facing
// log/feature-usage reads use this to mask real model names on the read path
// (WIS-515).
//
// Unscoped is required: Token uses gorm.DeletedAt (soft delete via Token.Delete),
// and system keys are rotated/soft-deleted over time. Historical logs and
// feature-usage rows still carry the old token_id, so the hidden set must cover
// soft-deleted tokens too — otherwise pre-WIS-505 rows on a rotated system key
// would resurface their raw model to end users. Identification is strictly
// user_id + hidden — never a model-name string — so a normal API key calling the
// same real model is never affected. A failed lookup returns nil and logs
// loudly; new writes are still protected by WIS-505 write-time masking, only
// historical rows would be at risk during such a failure.
func getHiddenSystemTokenIdsForUser(userId int) []int {
	if userId <= 0 {
		return nil
	}
	var ids []int
	if err := DB.Unscoped().Model(&Token{}).Where("user_id = ? AND hidden = true", userId).Pluck("id", &ids).Error; err != nil {
		common.SysError(fmt.Sprintf("failed to load hidden system token ids for user %d: %s", userId, err.Error()))
		return nil
	}
	return ids
}

// maskHiddenSystemLogsForUser rewrites ModelName to the system alias for any log
// whose token_id is one of the user's hidden system tokens. This is the
// read-side guarantee (WIS-515): rows written before WIS-505's write-time
// masking — or via any path that stored a real model_name — never surface the
// real upstream model to end users. formatUserLogs has already stripped the
// admin-only Other fields (upstream_model_name / is_model_mapped).
func maskHiddenSystemLogsForUser(logs []*Log, hiddenTokenIds map[int]bool) {
	if len(hiddenTokenIds) == 0 {
		return
	}
	for _, l := range logs {
		if l != nil && l.TokenId != 0 && hiddenTokenIds[l.TokenId] {
			l.ModelName = common.MaskedSystemModelAlias
		}
	}
}

// FormatAdminLogs removes root-only diagnostics while retaining operational
// admin_info. Root callers must not pass their results through this formatter.
func FormatAdminLogs(logs []*Log) {
	for i := range logs {
		logs[i].formatForViewer(logOtherVisibilityAdmin)
	}
}

// FormatRootLogs normalizes legacy metadata into the current scoped shape
// without removing root-only diagnostics.
func FormatRootLogs(logs []*Log) {
	for i := range logs {
		logs[i].formatForViewer(logOtherVisibilityRoot)
	}
}

func (log *Log) formatForViewer(visibility logOtherVisibility) {
	if log.Type == LogTypeError || log.Type == LogTypeRefund {
		log.Content = common.PublicErrorText(log.Content)
	}
	log.Other = common.PublicErrorFieldsJSON(formatLogOtherJSON(log.Other, visibility))
}

func GetLogByTokenId(tokenId int) (logs []*Log, err error) {
	order := "id desc"
	if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		order = clickHouseLogOrder("")
	}
	err = LOG_DB.Model(&Log{}).Where("token_id = ?", tokenId).Order(order).Limit(common.MaxRecentItems).Find(&logs).Error
	formatUserLogs(logs, 0)
	// WIS-515: if this token is a hidden system token, mask real model names on
	// the read path (defense for historical rows; new writes already masked at
	// write time by WIS-505). All rows here belong to this one token.
	if tokenId > 0 {
		if t, e := GetTokenById(tokenId); e == nil && t.Hidden {
			for _, l := range logs {
				l.ModelName = common.MaskedSystemModelAlias
			}
		}
	}
	return logs, err
}

func RecordLog(userId int, logType int, content *common.Message) {
	if logType == LogTypeConsume && !common.LogConsumeEnabled {
		return
	}
	username, _ := GetUsernameById(userId, false)
	other := NewLogOther()
	log := &Log{
		UserId:    userId,
		Username:  username,
		CreatedAt: common.GetTimestamp(),
		Type:      logType,
		Content:   other.setContent([]*common.Message{content}),
		Other:     other.JSONString(),
	}
	err := createLog(log)
	if err != nil {
		common.SysLog(common.LogText("failed to record log: %s", err.Error()))
	}
}

// RecordLogWithAdminInfo stores operator metadata under other.admin_info and
// an optional, user-visible operation descriptor under other.op for localization.
func RecordLogWithAdminInfo(userId int, logType int, content string, adminInfo *AuditAdminInfo, operation *AuditOperation, request ...*gin.Context) {
	if logType == LogTypeConsume && !common.LogConsumeEnabled {
		return
	}
	username, _ := GetUsernameById(userId, false)
	log := &Log{
		UserId:    userId,
		Username:  username,
		CreatedAt: common.GetTimestamp(),
		Type:      logType,
		Content:   content,
	}
	if logType == LogTypeManage {
		var c *gin.Context
		if len(request) > 0 {
			c = request[0]
		}
		actorRole := 0
		if c != nil {
			actorRole = c.GetInt("role")
		}
		RecordAuditLog(c, AuditLog{UserId: userId, Username: username, ActorRole: actorRole, Category: AuditCategoryOperation, Content: content, Other: AuditOther{AdminInfo: adminInfo, Op: operation}, Success: true})
		return
	}
	if len(request) > 0 && request[0] != nil {
		log.RequestId = request[0].GetString(common.RequestIdKey)
	}
	if adminInfo != nil || operation != nil {
		data, err := common.Marshal(AuditOther{AdminInfo: adminInfo, Op: operation})
		if err != nil {
			common.SysError("failed to encode log admin info: " + err.Error())
			return
		}
		log.Other = string(data)
	}
	if err := createLog(log); err != nil {
		common.SysLog("failed to record log: " + err.Error())
	}
}

// RecordLoginLog writes new login events to the independent audit table.
// username 由调用方传入（登录流程已持有用户对象），避免额外的数据库查询。
// content 为英文兜底文本（用于导出）；action+params 供前端本地化渲染。
// other 包含 login_method、user_agent 等结构化信息。
func RecordLoginLog(userId, actorRole int, username string, content string, ip string, action string, params map[string]any, other AuditOther, request ...*gin.Context) {
	other.Op = &AuditOperation{Action: action, Params: params}
	var c *gin.Context
	if len(request) > 0 {
		c = request[0]
	}
	RecordAuditLog(c, AuditLog{UserId: userId, Username: username, ActorRole: actorRole, Category: AuditCategoryLogin, Action: action, Content: content, Ip: ip, Other: other, Success: true})
}

// RecordOperationAuditLog writes new operation/security events to the audit table.
// logUserId 为日志归属者，管理审计日志应归属实际操作者；目标资源/用户放入
// action params。username 内部按 logUserId 查询。content 为英文兜底文本（供导出使用）。
// action+params 写入 Other.op，供前端本地化渲染（普通用户可见，不含敏感信息）。
// adminInfo 存放操作者身份（写入 Other.admin_info，普通用户查询时剥离）；
// auditInfo 存放路由/方法/结果等中间件兜底信息（写入 Other.audit_info，普通用户查询时剥离）。
func RecordOperationAuditLog(logUserId, actorRole int, content string, ip string, action string, params map[string]any, adminInfo *AuditAdminInfo, auditInfo *AuditRequestInfo, request ...*gin.Context) {
	username, _ := GetUsernameById(logUserId, false)
	other := AuditOther{
		Op:        &AuditOperation{Action: action, Params: params},
		AdminInfo: adminInfo,
		AuditInfo: auditInfo,
	}
	var c *gin.Context
	if len(request) > 0 {
		c = request[0]
	}
	category := AuditCategoryOperation
	if adminInfo == nil {
		category = AuditCategorySecurity
	}
	status, success := 200, true
	if auditInfo != nil {
		status = auditInfo.Status
		success = auditInfo.Success
	}
	RecordAuditLog(c, AuditLog{UserId: logUserId, Username: username, ActorRole: actorRole, Category: category, Action: action, Content: content, Ip: ip, Status: status, Success: success, Other: other})
}

func RecordTopupLog(userId int, content *common.Message, callerIp string, paymentMethod string, callbackPaymentMethod string) {
	username, _ := GetUsernameById(userId, false)
	other := NewLogOther()
	other.MergeAdmin(map[string]any{
		"server_ip":               common.GetIp(),
		"node_name":               common.NodeName,
		"caller_ip":               callerIp,
		"payment_method":          paymentMethod,
		"callback_payment_method": callbackPaymentMethod,
		"version":                 common.Version,
	})
	log := &Log{
		UserId:    userId,
		Username:  username,
		CreatedAt: common.GetTimestamp(),
		Type:      LogTypeTopup,
		Content:   other.setContent([]*common.Message{content}),
		Ip:        callerIp,
		Other:     other.JSONString(),
	}
	err := createLog(log)
	if err != nil {
		common.SysLog("failed to record topup log: " + err.Error())
	}
}

func RecordErrorLog(c *gin.Context, userId int, channelId int, modelName string, tokenName string, content string, tokenId int, useTimeSeconds int,
	isStream bool, group string, other *LogOther) {
	logger.LogInfo(c, fmt.Sprintf("record error log: userId=%d, channelId=%d, modelName=%s, tokenName=%s, content=%s", userId, channelId, modelName, tokenName, common.LocalLogPreview(content)))
	// Mask the user-facing model name for hidden tokens (zero DB; token_hidden is
	// set in TokenAuth / SetupContextForToken). Retain the real name in the
	// admin-only other.upstream_model_name for debugging.
	if c.GetBool("token_hidden") && modelName != "" {
		if other == nil {
			other = NewLogOther()
		}
		setLogOtherMappingIfAbsent(other, "upstream_model_name", modelName)
		modelName = common.MaskedSystemModelAlias
	}
	username := c.GetString("username")
	requestId := c.GetString(common.RequestIdKey)
	upstreamRequestId := c.GetString(common.UpstreamRequestIdKey)
	otherStr := other.JSONString()
	// 判断是否需要记录 IP
	needRecordIp := false
	if settingMap, err := GetUserSetting(userId, false); err == nil {
		if settingMap.RecordIpLog {
			needRecordIp = true
		}
	}
	log := &Log{
		UserId:           userId,
		Username:         username,
		CreatedAt:        common.GetTimestamp(),
		Type:             LogTypeError,
		Content:          content,
		PromptTokens:     0,
		CompletionTokens: 0,
		TokenName:        tokenName,
		ModelName:        modelName,
		Quota:            0,
		ChannelId:        channelId,
		TokenId:          tokenId,
		UseTime:          useTimeSeconds,
		IsStream:         isStream,
		Group:            group,
		Ip: func() string {
			if needRecordIp {
				return c.ClientIP()
			}
			return ""
		}(),
		RequestId:         requestId,
		UpstreamRequestId: upstreamRequestId,
		Other:             otherStr,
	}
	err := createLog(log)
	if err != nil {
		logger.LogError(c, "failed to record log: "+err.Error())
	}
}

type RecordConsumeLogParams struct {
	ChannelId        int               `json:"channel_id"`
	PromptTokens     int               `json:"prompt_tokens"`
	CompletionTokens int               `json:"completion_tokens"`
	ModelName        string            `json:"model_name"`
	TokenName        string            `json:"token_name"`
	Quota            int               `json:"quota"`
	Content          []*common.Message `json:"content"`
	TokenId          int               `json:"token_id"`
	UseTimeSeconds   int               `json:"use_time_seconds"`
	IsStream         bool              `json:"is_stream"`
	Group            string            `json:"group"`
	Other            *LogOther         `json:"other"`
	// BillingStage 业务计费阶段（WIS-499）：request=同步 chat/image 消费，
	// submit=异步视频首次提交。非空时 RecordConsumeLog 会从请求 header 解析归因
	// 注入 other.wischoicer（若 other 未预置），并写入 billing_stage。
	BillingStage string `json:"billing_stage"`

	// Analytics only. The relay knows whether the reported prompt excludes cache.
	PromptExcludesCache bool `json:"-"`
	// Audio and realtime pricing logs do not carry measured cache reads.
	AnalyticsCacheReadTokens *int `json:"-"`
}

// dashboardInputTokens normalizes the input denominator for analytics only.
// OpenAI and Gemini include cache in the prompt. Anthropic and older Claude
// conversions with split writes report ordinary input, reads and writes separately.
func dashboardInputTokens(prompt, read, written, normalized int, promptExcludesCache bool) int64 {
	if prompt < 0 || read < 0 || written < 0 {
		return 0
	}
	total := int64(prompt)
	if normalized > 0 {
		total = int64(normalized)
	} else if promptExcludesCache {
		if total > math.MaxInt64-int64(read)-int64(written) {
			return 0
		}
		total += int64(read) + int64(written)
	}
	if total < int64(read) {
		return 0
	}
	return total
}

func RecordConsumeLog(c *gin.Context, userId int, params RecordConsumeLogParams) {
	// Request plugin report hooks read what the request settled, whether or
	// not consume logs are kept.
	common.SetContextKey(c, constant.ContextKeyConsumeLog, &params)
	if !common.LogConsumeEnabled {
		return
	}
	var direct *DirectOperation
	if original, marked := c.Get("direct_billing_request_id"); marked {
		// 只认服务端登记的原单。结算回滚时不能把预扣额写成消费，也不回退到普通日志。
		if DB == nil || LOG_DB == nil {
			logger.LogWarn(c, common.LogText("direct consume log skipped: reason=database_unavailable"))
			return
		}
		id, _ := original.(string)
		op, err := LookupDirectOperation(userId, params.TokenId, id)
		if err != nil {
			logger.LogWarn(c, common.LogText("direct consume log skipped: reason=original_lookup_failed"))
			return
		}
		if op == nil || op.RequestID != id {
			logger.LogWarn(c, common.LogText("direct consume log skipped: reason=original_not_found"))
			return
		}
		if op.State != DirectSettled || op.LogState != "pending" {
			return
		}
		direct = op
		if params.Other == nil {
			params.Other = NewLogOther()
		}
		params.Other.SetAdmin("direct_operation_id", op.ID)
	} else {
		logger.LogInfo(c, fmt.Sprintf("record consume log: userId=%d, params=%s", userId, common.GetJsonString(params)))
	}
	// Mask the user-facing model name for hidden tokens (知言云策系统 key).
	// token_hidden is set in TokenAuth / SetupContextForToken (zero DB). The real
	// model name is retained in Other.upstream_model_name, which formatUserLogs
	// strips for non-admin queries, so admins can still debug. Billing is
	// unaffected: it reads relayInfo.OriginModelName, not this log row.
	if c.GetBool("token_hidden") && params.ModelName != "" {
		if params.Other == nil {
			params.Other = NewLogOther()
		}
		setLogOtherMappingIfAbsent(params.Other, "upstream_model_name", params.ModelName)
		params.ModelName = common.MaskedSystemModelAlias
	}
	username := c.GetString("username")
	requestId := c.GetString(common.RequestIdKey)
	upstreamRequestId := c.GetString(common.UpstreamRequestIdKey)
	createdAt := common.GetTimestamp()
	other := injectWischoicerConsumeOther(params.Other, c, params.BillingStage)
	content := other.setContent(params.Content)
	otherStr := other.JSONString()
	// 判断是否需要记录 IP
	needRecordIp := false
	if settingMap, err := GetUserSetting(userId, false); err == nil {
		if settingMap.RecordIpLog {
			needRecordIp = true
		}
	}
	log := &Log{
		UserId:           userId,
		Username:         username,
		CreatedAt:        createdAt,
		Type:             LogTypeConsume,
		Content:          content,
		PromptTokens:     params.PromptTokens,
		CompletionTokens: params.CompletionTokens,
		TokenName:        params.TokenName,
		ModelName:        params.ModelName,
		Quota:            params.Quota,
		ChannelId:        params.ChannelId,
		TokenId:          params.TokenId,
		UseTime:          params.UseTimeSeconds,
		IsStream:         params.IsStream,
		Group:            params.Group,
		Ip: func() string {
			if needRecordIp {
				return c.ClientIP()
			}
			return ""
		}(),
		RequestId:         requestId,
		UpstreamRequestId: upstreamRequestId,
		Other:             otherStr,
	}
	if direct != nil {
		written, err := projectDirectOperationLog(c, *direct, log)
		if err != nil {
			// 只记内部原单主键及固定原因，驱动错误可能包含被写入的值。
			reason := "projection_failed"
			switch {
			case errors.Is(err, context.Canceled):
				reason = "request_canceled"
			case errors.Is(err, context.DeadlineExceeded):
				reason = "deadline_exceeded"
			}
			logger.LogWarn(c, common.LogText("direct consume log pending: operation_id=%d reason=%s", direct.ID, reason))
		}
		if !written {
			return
		}
		params.Quota, params.ChannelId, createdAt = log.Quota, log.ChannelId, log.CreatedAt
	} else if err := createLog(log); err != nil {
		logger.LogError(c, "failed to record log: "+err.Error())
	}
	if common.DataExportEnabled {
		var metadata map[string]any
		if other != nil {
			metadata = other.public
		}
		cacheReadTokens, _ := metadata["cache_tokens"].(int)
		if params.AnalyticsCacheReadTokens != nil {
			cacheReadTokens = *params.AnalyticsCacheReadTokens
		}
		normalized, _ := metadata["input_tokens_total"].(int)
		// Settlement already normalizes the write total, including the 5m/1h breakdown.
		cacheCreationTokens, _ := metadata["cache_write_tokens"].(int)
		LogQuotaData(QuotaDataLogParams{
			UserID:              userId,
			Username:            username,
			ModelName:           params.ModelName,
			Quota:               params.Quota,
			CreatedAt:           createdAt,
			TokenUsed:           params.PromptTokens + params.CompletionTokens,
			InputTokens:         dashboardInputTokens(params.PromptTokens, cacheReadTokens, cacheCreationTokens, normalized, params.PromptExcludesCache),
			CacheReadTokens:     int64(cacheReadTokens),
			CacheCreationTokens: int64(cacheCreationTokens),
			UseGroup:            params.Group,
			TokenID:             params.TokenId,
			ChannelID:           params.ChannelId,
			NodeName:            common.NodeName,
		})
	}
}

type RecordTaskBillingLogParams struct {
	UserId            int
	LogType           int
	Content           []*common.Message
	ChannelId         int
	ModelName         string
	Quota             int
	TokenId           int
	Group             string
	Other             *LogOther
	NodeName          string // 任务发起节点；为空时回退当前节点
	RequestId         string
	UpstreamRequestId string
	// BillingStage 业务计费阶段（WIS-499）：submit=异步首次预扣，settle=异步差额补扣，refund=异步退款。
	// 异步日志的归因由调用方（taskBillingOther）从 task.PrivateData 快照预置进 Other.wischoicer，
	// 这里把 billing_stage 盖到已预置的 wischoicer 上；无归因的任务日志盖在 other 顶层。
	BillingStage string
}

func RecordTaskBillingLog(params RecordTaskBillingLogParams) {
	if params.LogType == LogTypeConsume && !common.LogConsumeEnabled {
		return
	}
	username, _ := GetUsernameById(params.UserId, false)
	tokenName := ""
	hidden := false
	if params.TokenId > 0 {
		if token, err := GetTokenById(params.TokenId); err == nil {
			tokenName = token.Name
			hidden = token.Hidden
		}
	}
	// Mask the user-facing model name for hidden tokens. The token was already
	// loaded above for tokenName (no extra query). The real name is retained in
	// the admin-only Other.upstream_model_name (stripped for non-admin queries by
	// formatUserLogs). Async billing is unaffected: it reads
	// PrivateData.BillingContext.OriginModelName, not this log row.
	if hidden && params.ModelName != "" {
		if params.Other == nil {
			params.Other = NewLogOther()
		}
		setLogOtherMappingIfAbsent(params.Other, "upstream_model_name", params.ModelName)
		params.ModelName = common.MaskedSystemModelAlias
	}
	createdAt := common.GetTimestamp()
	other := stampWischoicerBillingStage(params.Other, params.BillingStage)
	content := other.setContent(params.Content)
	log := &Log{
		UserId:            params.UserId,
		Username:          username,
		CreatedAt:         createdAt,
		Type:              params.LogType,
		Content:           content,
		TokenName:         tokenName,
		ModelName:         params.ModelName,
		Quota:             params.Quota,
		ChannelId:         params.ChannelId,
		TokenId:           params.TokenId,
		Group:             params.Group,
		RequestId:         params.RequestId,
		UpstreamRequestId: params.UpstreamRequestId,
		Other:             other.JSONString(),
	}
	err := createLog(log)
	if err != nil {
		common.SysLog("failed to record task billing log: " + err.Error())
	}
	if params.LogType == LogTypeConsume && common.DataExportEnabled {
		nodeName := params.NodeName
		if nodeName == "" {
			nodeName = common.NodeName
		}
		LogQuotaData(QuotaDataLogParams{
			UserID:    params.UserId,
			Username:  username,
			ModelName: params.ModelName,
			Quota:     params.Quota,
			CreatedAt: createdAt,
			UseGroup:  params.Group,
			TokenID:   params.TokenId,
			ChannelID: params.ChannelId,
			NodeName:  nodeName,
		})
	}
}

func setLogOtherMappingIfAbsent(other *LogOther, key string, value any) {
	if other == nil {
		return
	}
	if snapshot := other.Snapshot(); snapshot != nil {
		if _, exists := snapshot[key]; exists {
			return
		}
		if adminInfo, ok := snapshot[logOtherAdminInfoKey].(map[string]any); ok {
			if _, exists := adminInfo[key]; exists {
				return
			}
		}
	}
	// Keep the fork's top-level mapping shape so existing admin log UI remains
	// compatible; formatLogOtherJSON removes these keys for user projections.
	other.SetPublic(key, value)
}

func copyLogOtherPublicMap(other *LogOther, key string) (map[string]any, bool) {
	if other == nil {
		return nil, false
	}
	value, ok := other.Snapshot()[key].(map[string]any)
	if !ok {
		return nil, false
	}
	copyValue := make(map[string]any, len(value))
	for k, v := range value {
		copyValue[k] = v
	}
	return copyValue, true
}

// injectWischoicerConsumeOther 把业务归因注入同步消费日志的 other。
// 若 other 已预置 wischoicer（异步 submit 阶段快照），仅补 billing_stage；
// 否则经 ResolveWischoicerAttribution 解析：缺企业头的归因要先确认付费 Key 属主，
// 未确认则不写入，登录 ID 不会被记成企业 ID。无归因时不写入，保证历史普通消耗不被误伤。
func injectWischoicerConsumeOther(other *LogOther, c *gin.Context, billingStage string) *LogOther {
	if !common.WischoicerIsValidBillingStage(billingStage) {
		return other
	}
	if other == nil {
		other = NewLogOther()
	}
	if w, ok := copyLogOtherPublicMap(other, "wischoicer"); ok {
		w["billing_stage"] = billingStage
		other.SetPublic("wischoicer", w)
		return other
	}
	if c == nil || c.Request == nil {
		return other
	}
	if attr := ResolveWischoicerAttribution(c); attr != nil {
		other.SetPublic("wischoicer", attr.ToOtherMap(billingStage))
	}
	return other
}

// stampWischoicerBillingStage 把 billing_stage 盖到日志上：有归因时盖在 other.wischoicer 里，
// 没有归因的任务日志盖在 other 顶层。异步 settle/refund 的归因由 taskBillingOther 从
// task.PrivateData 快照预置；billing_stage 由调用方按差额/退款语义传入。回执的 entry_id 按
// 阶段命名，阶段必须在日志里写着，不能靠「查询结果里的第一条」去猜。
func stampWischoicerBillingStage(other *LogOther, billingStage string) *LogOther {
	if !common.WischoicerIsValidBillingStage(billingStage) || other == nil {
		return other
	}
	if w, ok := copyLogOtherPublicMap(other, "wischoicer"); ok {
		w["billing_stage"] = billingStage
		other.SetPublic("wischoicer", w)
		return other
	}
	other.SetPublic("billing_stage", billingStage)
	return other
}

// LogFilter holds usage-log search criteria. Personal queries scope the logs
// by user ID before applying these filters.
type LogFilter struct {
	Type              int
	StartTimestamp    int64
	EndTimestamp      int64
	ModelName         string
	Username          string
	TokenName         string
	Channel           int
	Group             string
	RequestId         string
	UpstreamRequestId string
}

func (f LogFilter) apply(tx *gorm.DB) (*gorm.DB, error) {
	var err error
	if f.Type != LogTypeUnknown {
		tx = tx.Where("logs.type = ?", f.Type)
	}
	if tx, err = applyExplicitLogTextFilter(tx, "logs.model_name", f.ModelName); err != nil {
		return nil, err
	}
	if tx, err = applyExplicitLogTextFilter(tx, "logs.username", f.Username); err != nil {
		return nil, err
	}
	if f.TokenName != "" {
		tx = tx.Where("logs.token_name = ?", f.TokenName)
	}
	if f.RequestId != "" {
		tx = tx.Where("logs.request_id = ?", f.RequestId)
	}
	if f.UpstreamRequestId != "" {
		tx = tx.Where("logs.upstream_request_id = ?", f.UpstreamRequestId)
	}
	if f.StartTimestamp != 0 {
		tx = tx.Where("logs.created_at >= ?", f.StartTimestamp)
	}
	if f.EndTimestamp != 0 {
		tx = tx.Where("logs.created_at <= ?", f.EndTimestamp)
	}
	if f.Channel != 0 {
		tx = tx.Where("logs.channel_id = ?", f.Channel)
	}
	if f.Group != "" {
		tx = tx.Where("logs."+logGroupCol+" = ?", f.Group)
	}
	return tx, nil
}

func GetAllLogs(filter LogFilter, startIdx int, num int) (logs []*Log, total int64, err error) {
	tx, err := filter.apply(LOG_DB)
	if err != nil {
		return nil, 0, err
	}
	err = tx.Model(&Log{}).Count(&total).Error
	if err != nil {
		return nil, 0, err
	}
	order := "logs.created_at desc, logs.id desc"
	if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		order = clickHouseLogOrder("logs.")
	}
	err = tx.Order(order).Limit(num).Offset(startIdx).Find(&logs).Error
	if err != nil {
		return nil, 0, err
	}
	if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		assignDisplayLogIds(logs, startIdx)
	}

	channelIds := types.NewSet[int]()
	for _, log := range logs {
		if log.ChannelId != 0 {
			channelIds.Add(log.ChannelId)
		}
	}

	if channelIds.Len() > 0 {
		var channels []struct {
			Id   int    `gorm:"column:id"`
			Name string `gorm:"column:name"`
		}
		if common.MemoryCacheEnabled {
			// Cache get channel
			for _, channelId := range channelIds.Items() {
				if cacheChannel, err := CacheGetChannel(channelId); err == nil {
					channels = append(channels, struct {
						Id   int    `gorm:"column:id"`
						Name string `gorm:"column:name"`
					}{
						Id:   channelId,
						Name: cacheChannel.Name,
					})
				}
			}
		} else {
			// Bulk query channels from DB
			if err = DB.Table("channels").Select("id, name").Where("id IN ?", channelIds.Items()).Find(&channels).Error; err != nil {
				return logs, total, err
			}
		}
		channelMap := make(map[int]string, len(channels))
		for _, channel := range channels {
			channelMap[channel.Id] = channel.Name
		}
		for i := range logs {
			logs[i].ChannelName = channelMap[logs[i].ChannelId]
		}
	}

	return logs, total, err
}

const logSearchCountLimit = 10000

// applyUserLogModelFilter applies the user-facing model filter with WIS-515
// hardening: filtering by the masked system alias must surface hidden system-key
// rows (including historical rows that still carry the real model name), while
// filtering by a real model name must never surface hidden system rows.
// Identification is by token_id + hidden, never by model-name string, so a normal
// API key calling the same model is unaffected.
func applyUserLogModelFilter(tx *gorm.DB, modelName string, hiddenIds []int) (*gorm.DB, error) {
	if modelName == "" {
		return tx, nil
	}
	if modelName == common.MaskedSystemModelAlias {
		if len(hiddenIds) > 0 {
			return tx.Where("(logs.model_name = ? OR logs.token_id IN ?)", modelName, hiddenIds), nil
		}
		return tx.Where("logs.model_name = ?", modelName), nil
	}
	var err error
	if tx, err = applyExplicitLogTextFilter(tx, "logs.model_name", modelName); err != nil {
		return nil, err
	}
	if len(hiddenIds) > 0 {
		tx = tx.Where("logs.token_id NOT IN ?", hiddenIds)
	}
	return tx, nil
}

func GetUserLogs(userId int, filter LogFilter, startIdx int, num int) (logs []*Log, total int64, err error) {
	// WIS-515: load the user's hidden system token ids once. Used both to keep the
	// model filter from leaking historical system-key rows and to mask any real
	// model_name still stored on such rows at read time.
	hiddenIds := getHiddenSystemTokenIdsForUser(userId)
	hiddenSet := make(map[int]bool, len(hiddenIds))
	for _, id := range hiddenIds {
		hiddenSet[id] = true
	}
	// WIS-515: the model filter needs token-id-aware hardening, so ModelName is
	// excluded from LogFilter.apply and applied by applyUserLogModelFilter below.
	modelName := filter.ModelName
	filter.ModelName = ""
	tx, err := filter.apply(LOG_DB.Where("logs.user_id = ?", userId))
	if err != nil {
		return nil, 0, err
	}

	// WIS-515: harden the model filter against historical system-key rows (written
	// before WIS-505's write-time masking, so they still carry the real model name).
	if tx, err = applyUserLogModelFilter(tx, modelName, hiddenIds); err != nil {
		return nil, 0, err
	}
	err = tx.Model(&Log{}).Limit(logSearchCountLimit).Count(&total).Error
	if err != nil {
		common.SysError("failed to count user logs: " + err.Error())
		return nil, 0, errors.New("查询日志失败")
	}
	order := "logs.id desc"
	if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		order = clickHouseLogOrder("logs.")
	}
	err = tx.Order(order).Limit(num).Offset(startIdx).Find(&logs).Error
	if err != nil {
		common.SysError("failed to search user logs: " + err.Error())
		return nil, 0, errors.New("查询日志失败")
	}

	formatUserLogs(logs, startIdx)
	maskHiddenSystemLogsForUser(logs, hiddenSet)
	return logs, total, err
}

// StreamAllLogs calls fn with each log matching filter, newest first, as an
// administrator with role sees it. Rows are read one at a time, so an export
// never holds the whole result in memory.
func StreamAllLogs(ctx context.Context, filter LogFilter, role int, fn func(*Log) error) error {
	tx, err := filter.apply(LOG_DB.WithContext(ctx))
	if err != nil {
		return err
	}
	visibility := logOtherVisibilityAdmin
	if role >= common.RoleRootUser {
		visibility = logOtherVisibilityRoot
	}
	channelNames := make(map[int]string)
	return streamLogs(tx, "logs.created_at desc, logs.id desc", func(log *Log) error {
		if log.ChannelId != 0 {
			name, ok := channelNames[log.ChannelId]
			if !ok {
				if channel, err := CacheGetChannel(log.ChannelId); err == nil {
					name = channel.Name
				}
				channelNames[log.ChannelId] = name
			}
			log.ChannelName = name
		}
		log.formatForViewer(visibility)
		return fn(log)
	})
}

// StreamUserLogs is StreamAllLogs for one user's own logs, shaped like the
// user log list.
func StreamUserLogs(ctx context.Context, userId int, filter LogFilter, fn func(*Log) error) error {
	// WIS-515: the export path applies the same hidden-system-token masking as
	// GetUserLogs — user-facing reads must never surface real model names of
	// hidden system-key rows.
	hiddenIds := getHiddenSystemTokenIdsForUser(userId)
	hiddenSet := make(map[int]bool, len(hiddenIds))
	for _, id := range hiddenIds {
		hiddenSet[id] = true
	}
	modelName := filter.ModelName
	filter.ModelName = ""
	tx, err := filter.apply(LOG_DB.WithContext(ctx).Where("logs.user_id = ?", userId))
	if err != nil {
		return err
	}
	if tx, err = applyUserLogModelFilter(tx, modelName, hiddenIds); err != nil {
		return err
	}
	count := 0
	return streamLogs(tx, "logs.id desc", func(log *Log) error {
		count++
		log.Id = count
		log.ChannelName = ""
		log.formatForViewer(logOtherVisibilityUser)
		if hiddenSet[log.TokenId] {
			log.ModelName = common.MaskedSystemModelAlias
		}
		return fn(log)
	})
}

func streamLogs(tx *gorm.DB, order string, fn func(*Log) error) error {
	if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		order = clickHouseLogOrder("logs.")
	}
	rows, err := tx.Model(&Log{}).Order(order).Rows()
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var log Log
		if err := LOG_DB.ScanRows(rows, &log); err != nil {
			return err
		}
		if err := fn(&log); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return reportDirectDatabaseError(tx, err)
	}
	return nil
}

type Stat struct {
	Quota int `json:"quota"`
	Rpm   int `json:"rpm"`
	Tpm   int `json:"tpm"`
}

func SumUsedQuota(logType int, startTimestamp int64, endTimestamp int64, modelName string, username string, tokenName string, channel int, group string) (stat Stat, err error) {
	logs, err := applyExplicitLogTextFilter(LOG_DB, "logs.username", username)
	if err != nil {
		return stat, err
	}
	return sumUsedQuota(logs, startTimestamp, endTimestamp, modelName, tokenName, channel, group)
}

func SumUserUsedQuota(userId int, startTimestamp, endTimestamp int64, modelName, tokenName string, channel int, group string) (Stat, error) {
	if userId <= 0 {
		return Stat{}, common.NewMessage("Invalid user ID")
	}
	return sumUsedQuota(LOG_DB.Where("logs.user_id = ?", userId), startTimestamp, endTimestamp, modelName, tokenName, channel, group)
}

func sumUsedQuota(logs *gorm.DB, startTimestamp, endTimestamp int64, modelName, tokenName string, channel int, group string) (stat Stat, err error) {
	filter := LogFilter{Type: LogTypeConsume, ModelName: modelName, TokenName: tokenName, Channel: channel, Group: group}
	logs, err = filter.apply(logs.Table("logs"))
	if err != nil {
		return stat, err
	}
	// Quota uses the requested time range. Rates use the same logs over the last minute.
	logs = logs.Session(&gorm.Session{})
	quotaQuery := logs.Select("COALESCE(sum(quota), 0) quota")
	if startTimestamp != 0 {
		quotaQuery = quotaQuery.Where("created_at >= ?", startTimestamp)
	}
	if endTimestamp != 0 {
		quotaQuery = quotaQuery.Where("created_at <= ?", endTimestamp)
	}
	rpmTpmQuery := logs.Select("count(*) rpm, COALESCE(sum(prompt_tokens), 0) + COALESCE(sum(completion_tokens), 0) tpm").
		Where("created_at >= ?", time.Now().Add(-time.Minute).Unix())
	if err := quotaQuery.Scan(&stat).Error; err != nil {
		common.SysError(common.LogText("failed to query log stat: %s", err.Error()))
		return stat, common.NewMessage("Failed to query statistics")
	}
	var rateStat struct {
		Rpm int
		Tpm int
	}
	if err := rpmTpmQuery.Scan(&rateStat).Error; err != nil {
		common.SysError(common.LogText("failed to query rpm/tpm stat: %s", err.Error()))
		return stat, common.NewMessage("Failed to query statistics")
	}
	stat.Rpm = rateStat.Rpm
	stat.Tpm = rateStat.Tpm

	return stat, nil
}

func SumUsedToken(logType int, startTimestamp int64, endTimestamp int64, modelName string, username string, tokenName string) (token int) {
	tx := LOG_DB.Table("logs").Select("COALESCE(sum(prompt_tokens), 0) + COALESCE(sum(completion_tokens), 0)")
	if username != "" {
		tx = tx.Where("username = ?", username)
	}
	if tokenName != "" {
		tx = tx.Where("token_name = ?", tokenName)
	}
	if startTimestamp != 0 {
		tx = tx.Where("created_at >= ?", startTimestamp)
	}
	if endTimestamp != 0 {
		tx = tx.Where("created_at <= ?", endTimestamp)
	}
	if modelName != "" {
		tx = tx.Where("model_name = ?", modelName)
	}
	tx.Where("type = ?", LogTypeConsume).Scan(&token)
	return token
}

func CountOldLog(ctx context.Context, targetTimestamp int64) (int64, error) {
	var total int64
	if err := LOG_DB.WithContext(ctx).Model(&Log{}).Where("created_at < ?", targetTimestamp).Count(&total).Error; err != nil {
		return 0, err
	}
	return total, nil
}

func DeleteOldLogBatch(ctx context.Context, targetTimestamp int64, limit int) (int64, error) {
	if limit <= 0 {
		limit = 100
	}
	if nil != ctx.Err() {
		return 0, ctx.Err()
	}

	if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		// ClickHouse DELETE is a heavy mutation that rewrites data parts, so
		// per-batch mutations would be pathologically slow. Remove all matching
		// rows in a single synchronous mutation regardless of limit; the reported
		// count lets the caller's progress loop complete in one pass.
		total, err := CountOldLog(ctx, targetTimestamp)
		if err != nil {
			return 0, err
		}
		if total == 0 {
			return 0, nil
		}
		if err := LOG_DB.WithContext(ctx).Exec(
			"ALTER TABLE logs DELETE WHERE created_at < ? SETTINGS mutations_sync = 1",
			targetTimestamp,
		).Error; err != nil {
			return 0, err
		}
		return total, nil
	}

	result := LOG_DB.WithContext(ctx).Where("created_at < ?", targetTimestamp).Limit(limit).Delete(&Log{})
	if nil != result.Error {
		return 0, result.Error
	}
	return result.RowsAffected, nil
}
