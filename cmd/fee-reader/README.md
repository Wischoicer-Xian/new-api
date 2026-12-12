# 知言云策积分只读进程

仅用于生产 SQLite 同机部署。独立构建 `CGO_ENABLED=0 go build ./cmd/fee-reader`，将包含实时 WAL 和 SHM 的目录只读挂载到 /data。无需启动主程序、迁移数据库或执行任务。进程监听 3000，仅绑定宿主机回环端口，边缘层限制来源为用户服务，禁止记录凭据。

GET /api/internal/wischoicer/fees/:id/{balance,analytics,summary,tasks,details} 使用 X-Wischoicer-Fee-Read-Token，复用 WISCHOICER_FEE_READ_TOKEN 与可选 NEXT 槽。仅返回额度或原有用户级用量数据。生产不切换模型流量。数据库拆分、迁移或更改计价单位时必须同步验证只读进程。
