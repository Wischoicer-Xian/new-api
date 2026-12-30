package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/router"
)

// 与普通 HTTP 服务共用原有的结算排空机制，监听失败只影响转写。
// 这里不挂载普通 API、管理、静态资源、访问日志或代理中间件。
func startInternalASR(primary *http.Server, shutdown *accountingShutdown) func() {
	addr, handler := router.ASRInternalHandler()
	if handler == nil {
		return func() {}
	}
	_, port, _ := net.SplitHostPort(primary.Addr)
	_, internalPort, _ := net.SplitHostPort(addr)
	publicPort, _ := strconv.Atoi(port)
	asrPort, _ := strconv.Atoi(internalPort)
	if publicPort == asrPort {
		common.SysError(common.LogText("Internal ASR disabled: requires a separate port"))
		return func() {}
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		common.SysError(common.LogText("Internal ASR listener unavailable"))
		return func() {}
	}
	handlers := &httpAccountingDrain{handler: handler}
	base, cancel := context.WithCancel(context.Background())
	server := &http.Server{Handler: handlers, ConnContext: primary.ConnContext, BaseContext: func(net.Listener) context.Context { return base },
		ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 15 * time.Second, MaxHeaderBytes: 16 << 10}
	drainMain := shutdown.drainHandlers
	shutdown.drainHandlers = func(ctx context.Context) error {
		return errors.Join(handlers.Drain(ctx), drainMain(ctx))
	}
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			common.SysError(common.LogText("Internal ASR listener stopped"))
		}
	}()
	return func() {
		cancel()
		_ = server.Close()
	}
}
