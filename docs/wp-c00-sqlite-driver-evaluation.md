# Client SQLite 本地存储支持说明

> 详细评估与验收证据见主仓 docs/specs，未随本仓发布。

推荐：`modernc.org/sqlite`（纯 Go、无 CGO）+ `journal_mode=WAL` + `synchronous=FULL`，由 `internal/localstore` Adapter 单点打开，版本锁单一 go.mod/go.sum；库放本机持久卷（NTFS）。排除：`github.com/mattn/go-sqlite3`（CGO 绑定）；网络共享/映射盘、云同步目录、临时目录、内存盘/虚盘。

WAL 仅由 localstore Adapter 在可确认全新初始化时设置一次，此后每次打开只核验不切换；打开失败/只读/独占未取得/损坏待恢复、活跃读者未 checkpoint、或业务代码临时切 journal_mode 时，一律不许切。

宿主独占用 OS 级锁（Windows 独占文件句柄/命名互斥），与 SQLite 事务锁分离；未取得独占不写、不接管。关库顺序：停新操作 → 有界收尾 → checkpoint → 关闭连接 → 释放独占。

一次本地写入成功不构成"受支持"；支持以文件系统判定、锁与刷盘检查及断电证据为准。
