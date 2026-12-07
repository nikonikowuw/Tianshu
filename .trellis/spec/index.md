# Spec Index

Tianshu 的持久契约入口。当前已完成 `server/` 与 `web/` 基础框架底座（平台底座、前端壳与单二进制构建）以及按严格分层 DAG 组织的 PRD M1–M9 全部核心业务垂直切片：`audit`（审计落库与保留期清理）、`access`（RBAC 底座与角色/权限管理）、`navigation`（动态菜单树与权限过滤）、`files`（多驱动对象存储、通用/头像隔离与双写补偿）、`account`（统一认证、Refresh 轮换重放检测、活跃会话管理、用户 CRUD 与个人中心资料/头像/改密）、`setup`（首次初始化向导）与 `dashboard`（实时聚合统计仪表盘）。以下文档作为持久契约持续对齐。

| 领域     | 索引                                     | 内容                                                          |
| -------- | ---------------------------------------- | ------------------------------------------------------------- |
| Backend  | [backend/index.md](./backend/index.md)   | Go 架构、风格、API、安全、数据模型、测试                      |
| Frontend | [frontend/index.md](./frontend/index.md) | 目录与依赖、API/认证接线、UI/i18n、服务端 DataTable、测试门禁 |
| Workflow | [workflow/index.md](./workflow/index.md) | 功能分支与 PR（Squash Merge）、Git commit、Code Review        |
| Guides   | [guides/index.md](./guides/index.md)     | mini-trellis 记忆层与维护方式                                 |

阅读顺序建议：`index` → 对应领域的 `index` → 具体文档。跨领域改动至少同时读 Backend/Frontend 的 API 契约与 Workflow。
