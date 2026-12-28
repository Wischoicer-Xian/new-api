package router

import (
	"github.com/QuantumNous/new-api/controller"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/gin-gonic/gin"
)

// SetReceiptRouter registers the receipt routes (WIS #83 / #88). A caller reads
// a receipt to learn whether the money of one asynchronous task, one
// synchronous call or one submission whose outcome is unknown has been
// settled. The three routes share one response; subject.kind tells them apart.
func SetReceiptRouter(router *gin.Engine) {
	taskReceiptRouter := router.Group("/v1/tasks")
	taskReceiptRouter.Use(middleware.RouteTag("relay"), middleware.TokenAuth())
	{
		// Asynchronous task. The path parameter keeps the name every /v1/tasks
		// route uses for it.
		taskReceiptRouter.GET("/:key/receipt", controller.GetTaskReceipt)
	}

	receiptRouter := router.Group("/v1")
	receiptRouter.Use(middleware.RouteTag("relay"), middleware.TokenAuth())
	{
		// Synchronous call. request_id is the X-Oneapi-Request-Id of the call.
		receiptRouter.GET("/requests/:request_id/receipt", controller.GetRequestReceipt)
		// Submission located by its idempotency key, which travels in the query
		// string because it may contain "/".
		receiptRouter.GET("/task-submits/receipt", controller.GetTaskSubmitReceipt)
	}
}
