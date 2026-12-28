// 独立只读进程：不启动主库迁移、后台任务、支付或模型转发。
package main

import (
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/controller"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func routes() *gin.Engine {
	r := gin.New()
	r.Use(gin.RecoveryWithWriter(nil))
	r.GET("/healthz", func(c *gin.Context) {
		var id int
		if err := model.DB.WithContext(c.Request.Context()).Raw("SELECT id FROM users LIMIT 1").Scan(&id).Error; err != nil {
			c.Status(http.StatusServiceUnavailable)
			return
		}
		c.Status(http.StatusOK)
	})
	api := r.Group("/api/internal/wischoicer/fees/:id", middleware.WischoicerFeeReadAuth(), func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		id, err := strconv.Atoi(c.Param("id"))
		if err != nil || id <= 0 {
			c.AbortWithStatus(http.StatusBadRequest)
			return
		}
		u, err := model.GetUserById(id, false)
		if err != nil || u.Status != common.UserStatusEnabled {
			c.AbortWithStatus(http.StatusForbidden)
			return
		}
		c.Set("id", id)
		c.Set("balance", gin.H{"quota": u.Quota, "used_quota": u.UsedQuota})
	})
	api.GET("/balance", func(c *gin.Context) { common.ApiSuccess(c, c.MustGet("balance")) })
	api.GET("/summary", controller.GetFeatureUsageSummary)
	api.GET("/tasks", controller.GetManagedFeatureUsageTasks)
	api.GET("/details", controller.GetManagedFeatureUsageDetails)
	api.GET("/analytics", controller.GetFeatureUsageAnalytics)
	return r
}

func main() {
	common.WischoicerFeeReadToken = strings.TrimSpace(os.Getenv(common.EnvWischoicerFeeReadToken))
	common.WischoicerFeeReadTokenNext = strings.TrimSpace(os.Getenv(common.EnvWischoicerFeeReadTokenNext))
	if common.WischoicerFeeReadToken == "" {
		log.Fatal("missing fee read credential")
	}
	db, err := gorm.Open(sqlite.Open("file:/data/one-api.db?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(2000)"), &gorm.Config{})
	if err != nil {
		log.Fatal(err)
	}
	pool, err := db.DB()
	if err != nil {
		log.Fatal(err)
	}
	pool.SetMaxOpenConns(4)
	model.DB, model.LOG_DB = db, db
	server := &http.Server{Addr: ":3000", Handler: routes(), ReadHeaderTimeout: 3 * time.Second, WriteTimeout: 15 * time.Second, IdleTimeout: 30 * time.Second}
	log.Fatal(server.ListenAndServe())
}
