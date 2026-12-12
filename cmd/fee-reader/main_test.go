package main

import (
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestReadOnlyMappedBalance(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	old, token := model.DB, common.WischoicerFeeReadToken
	t.Cleanup(func() { model.DB = old; common.WischoicerFeeReadToken = token })
	model.DB = db
	require.NoError(t, db.AutoMigrate(&model.User{}))
	require.NoError(t, db.Create(&model.User{Id: 7, Username: "example", Status: common.UserStatusEnabled, Quota: 42}).Error)
	common.WischoicerFeeReadToken = "test-reader"
	r := routes()
	health := httptest.NewRecorder()
	r.ServeHTTP(health, httptest.NewRequest("GET", "/healthz", nil))
	require.Equal(t, 200, health.Code)
	assert.Empty(t, health.Body.String())
	for _, tc := range []struct {
		method, path, credential string
		want                     int
	}{
		{"GET", "7/balance", "", 401},
		{"GET", "7/balance", "wrong", 401},
		{"GET", "7/balance?user_id=8", "test-reader", 200},
		{"GET", "8/balance", "test-reader", 403},
		{"POST", "7/balance", "test-reader", 404},
		{"GET", "7/keys", "test-reader", 404},
	} {
		req := httptest.NewRequest(tc.method, "/api/internal/wischoicer/fees/"+tc.path, nil)
		req.Header.Set(middleware.HeaderWischoicerFeeReadToken, tc.credential)
		res := httptest.NewRecorder()
		r.ServeHTTP(res, req)
		require.Equal(t, tc.want, res.Code, tc.path)
		if tc.want == 200 {
			assert.JSONEq(t, `{"success":true,"message":"","data":{"quota":42,"used_quota":0}}`, res.Body.String())
		}
	}
}
