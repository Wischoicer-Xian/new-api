package controller

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/asrlive"
	"github.com/QuantumNous/new-api/relay/asrprovider"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

// ASRGateway 仅用于独立受控入口。Dialer 只能由回环测试显式注入。
type ASRGateway struct {
	Quote                       model.ASRQuote
	Policy                      middleware.ASRPolicy
	Sessions, Receipts          bool
	QuotaPerSecond, UnitSamples int64
	PriceVersion                string
	Dialer                      *websocket.Dialer
}

func (a ASRGateway) config(id string) model.ASRConfig {
	p := a.Policy
	return model.ASRConfig{
		Quote: a.Quote, OwnerID: p.OwnerID, TokenID: p.TokenID, ChannelID: p.ChannelID,
		ProductCode: p.ProductCode, Group: p.Group, Model: p.Model, GroupRequestID: id,
		PriceVersion: a.PriceVersion, QuotaPerSecond: a.QuotaPerSecond, UnitSamples: a.UnitSamples,
		AllowSingle: p.AllowSingle,
	}
}

func asrFailure(c *gin.Context, err error) {
	status, code := 503, "UNAVAILABLE"
	switch {
	case errors.Is(err, model.ErrASRNotFound):
		status, code = 404, "NOT_FOUND"
	case errors.Is(err, model.ErrASRInvalid):
		status, code = 400, "INVALID_ARGUMENT"
	case errors.Is(err, model.ErrASRConflict):
		status, code = 409, "CONFLICT"
	case errors.Is(err, model.ErrASRRevoked):
		status, code = 403, "ACCESS_REVOKED"
	}
	c.AbortWithStatusJSON(status, gin.H{"code": code, "message": i18n.ASRMessage(c, code)})
}

func (a ASRGateway) Receipt(c *gin.Context) {
	get := func(key string) (int64, error) {
		if !c.Request.URL.Query().Has(key) {
			return 0, nil
		}
		return strconv.ParseInt(c.Query(key), 10, 64)
	}
	cursor, e := get("cursor")
	rev, e2 := get("revision")
	if e != nil || e2 != nil {
		asrFailure(c, model.ErrASRInvalid)
		return
	}
	auth := middleware.CurrentASR(c)
	receipt, err := model.ASRReceiptPage(c.Request.Context(), auth.OwnerID, auth.TokenID, auth.ProductCode, c.Param("requestId"), cursor, rev)
	if err != nil {
		asrFailure(c, err)
		return
	}
	c.JSON(http.StatusOK, receipt)
}

type authorizedASR struct {
	*model.ASRStore
	policy         middleware.ASRPolicy
	access         middleware.ASRAccess
	lanes          int
	closeAttempted bool
}

var _ asrlive.MeteredStore = (*authorizedASR)(nil)

func (s *authorizedASR) Close(ctx context.Context, sent map[string]int64, code string) error {
	// 结算调用与兜底清理均在协议主协程。结果不明时不能用空进度再次结算。
	s.closeAttempted = true
	return s.ASRStore.Close(ctx, sent, code)
}

func (s *authorizedASR) CloseMetered(ctx context.Context, sent map[string]int64, code string, meters map[string]asrlive.Meter) error {
	s.closeAttempted = true
	return s.ASRStore.CloseMetered(ctx, sent, code, meters)
}

func (s authorizedASR) Open(ctx context.Context, in asrlive.Open) ([]asrlive.Stream, error) {
	if len(in.Sources) != s.lanes {
		return nil, model.ErrASRInvalid
	}
	if err := s.check(ctx); err != nil {
		return nil, err
	}
	return s.ASRStore.Open(ctx, in)
}

func (s authorizedASR) check(ctx context.Context) error {
	access, err := middleware.ASRRoute(ctx, s.policy)
	if err != nil {
		return err
	}
	if access != s.access {
		return model.ErrASRRevoked
	}
	return nil
}

func (s authorizedASR) Prepare(ctx context.Context) error {
	if err := s.check(ctx); err != nil {
		return err
	}
	return s.ASRStore.Prepare(ctx)
}

func (s authorizedASR) Grant(ctx context.Context, prev int64, sent map[string]int64) (asrlive.Grant, error) {
	if err := s.check(ctx); err != nil {
		return asrlive.Grant{}, err
	}
	return s.ASRStore.Grant(ctx, prev, sent)
}

func (s authorizedASR) Checkpoint(ctx context.Context, sent map[string]int64) error {
	if err := s.ASRStore.Checkpoint(ctx, sent); err != nil {
		return err
	}
	return s.check(ctx)
}

func (a ASRGateway) Session(c *gin.Context) {
	id := c.GetString(common.RequestIdKey)
	cfg := a.config(id)
	if !a.Sessions || !cfg.Valid() {
		asrFailure(c, model.ErrASRUnavailable)
		return
	}
	ctx := c.Request.Context()
	auth := middleware.CurrentASR(c)
	if auth.OwnerID != cfg.OwnerID || auth.TokenID != cfg.TokenID || auth.ProductCode != cfg.ProductCode ||
		auth.ChannelID != cfg.ChannelID || auth.Group != cfg.Group || auth.Model != cfg.Model {
		asrFailure(c, model.ErrASRRevoked)
		return
	}
	lanes := 2
	if c.GetHeader("X-Wischoicer-ASR-Lanes") == "1" {
		lanes = 1
	}
	store := &authorizedASR{ASRStore: model.NewASRStore(cfg), policy: a.Policy, access: auth, lanes: lanes}
	if err := store.Begin(ctx); err != nil {
		asrFailure(c, err)
		return
	}
	// 未开流的原号可安全归零。主协程异常退出时若已激活，不能把缺失的实发进度当作零帧。
	defer func() {
		if store.closeAttempted {
			return
		}
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		if err := store.Abandon(closeCtx); err != nil {
			common.SysError(common.LogText("ASR closing deferred for request %s", id))
		}
	}()
	upgrade := websocket.Upgrader{HandshakeTimeout: 5 * time.Second, Subprotocols: []string{"wischoicer.asr.v1"}, CheckOrigin: func(r *http.Request) bool { return len(r.Header.Values("Origin")) == 0 }}
	headers := http.Header{}
	headers.Set(common.RequestIdKey, id)
	headers.Set("Cache-Control", "no-store")
	ws, err := upgrade.Upgrade(c.Writer, c.Request, headers)
	if err != nil {
		return
	}
	defer ws.Close()
	dial := func(ctx context.Context, source, requestID string) (asrlive.Lane, error) {
		if err := store.check(ctx); err != nil {
			return nil, err
		}
		return asrprovider.Dial(ctx, asrprovider.Config{
			URL: auth.URL, APIKey: auth.APIKey, Model: auth.Model,
			ChannelID: auth.ChannelID, Dialer: a.Dialer,
			OnSession: func(upstreamID string) error {
				return store.BindSession(ctx, requestID, upstreamID)
			},
		}, source, requestID)
	}
	published, err := asrlive.ServeWithGrantStatus(ctx, ws, id, store, dial, func(code string) string { return i18n.ASRMessage(c, code) })
	if published {
		middleware.MarkASRGrantPublished(c)
	}
	if err != nil {
		common.SysLog(common.LogText("ASR session stopped before normal completion request=%s", id))
	}
}
