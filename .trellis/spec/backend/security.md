# Backend Security

安全基线是发布门禁，不是“后续增强”。任何认证、会话、上传、代理相关改动，都要同时更新本文件与测试。

## 1. 密码

- 使用 `argon2id`，禁止 MD5/SHA1/bcrypt 新用法。
- 基线参数：`memory=64 MiB`、`iterations=3`、`parallelism=2`、`salt=16 bytes`、`key=32 bytes`；写入 PHC 字符串（`$argon2id$v=19$m=65536,t=3,p=2$...`）。
- 参数可配置，但低于基线必须评审；登录成功时若参数已升级，用新参数 rehash 并更新。
- 密码长度 8–128 字符（遵循 NIST SP 800-63B 最低基线）；允许空格与所有 Unicode；不强制大小写/符号组合。
- 可选：接入 breached-password 列表；MVP 不做强制。
- 禁止日志、审计 metadata、错误信息中出现明文密码或哈希。
- 不存在的用户也要执行一次 dummy Argon2 校验，降低用户名枚举的时序差异。

## 2. Access Token

- JWT，`HS256`，密钥至少 32 字节随机值；生产环境缺失/使用默认值必须启动失败。
- Claims：`sub`（user id）、`sid`（session id）、`uname`（username 快照，用于审计记录；`JWTManager` 统一通过 `SignWithUsername` 签发，滚动升级后 ≤15 分钟过渡期内未含 `uname` 的旧 Token 写 `access` 审计时 `actor_username` 可为空并保留 `actor_id`，刷新后即补齐）、`iat`、`exp`、`iss=tianshu`、`aud=tianshu-web`。
- 有效期默认 15 分钟；允许 30 秒 clock skew；解析时固定算法，禁止接受 `none` 或客户端指定算法。
- **不把 roles/permissions 写进 JWT**。权限每次从缓存/数据库读取，角色变更才能立即生效。
- Access Token 只放前端内存；禁止 localStorage、sessionStorage、JS 可读 Cookie。
- 登出/禁用/删除用户后，Access Token 最多还有 15 分钟残余有效期（仅影响免实时会话校验的只读端点；所有管理端与个人中心写端点均实时核验账号与会话活跃态）；文档与测试必须明确这个窗口。

## 3. Refresh Token 与 Session

- 32 字节 `crypto/rand`，base64url 编码；数据库只存 SHA-256 哈希，禁止存明文。
- Cookie：`HttpOnly; Secure(生产); SameSite=Lax; Path=/api/v1/auth; Max-Age=7d`。
- 有效期默认 7 天；每次刷新轮换：旧 token 作废，新 token 写入，`last_used_at` 更新。
- **重放检测（独立历史表）**：采用独立表 `refresh_token_history`（归属 `account` 模块，至少包含 `token_hash`、`session_id`、`replaced_at`、`expires_at`），轮换时将旧 token 哈希写入历史表而非覆盖丢失，以识别任意代际已作废 token 的重放。
- 检测到超出并发宽限期的已作废 token 重放：立即吊销整个 `session_id`（含关联历史记录），写安全审计事件，返回 `401 AUTH_REFRESH_REUSED`。
- 并发刷新：同一 session 用行锁/`pg_advisory_xact_lock` 串行化；在 `replaced_at + 30~60s` 幂等宽限期内识别多标签页并发，避免互相误杀。
- 登出：吊销当前 session 并清 Cookie；清 Cookie 的 Path/属性必须与设置时一致。
- 改密：校验旧密码，在行锁事务（`SELECT ... FOR UPDATE`）内二次核验账号活跃态、当前会话仍活跃且密码哈希未被并发修改，随后写入新哈希并按 `revokeOtherSessions` 开关（默认 `true`）吊销除当前 session 外的所有会话；可选择轮换当前 session。
- 个人中心与活跃会话端点（`/api/v1/profile*`）：除 JWT 验签与用户活跃态检查外，每次请求校验调用者 `session_id` 在 `user_sessions` 中仍处于未吊销且未过期状态（写操作在按 `userID` 咨询锁串行化的事务内 `FOR SHARE` 校验，避免双设备并发互踢或与改密并发触发行锁 AB-BA 死锁），防止已被踢下线的旧设备在 Access Token 剩余窗口内反踢合法会话或篡改资料/密码。身份恢复端点 `GET /api/v1/auth/me` 同样校验 `session_id` 活跃态（不活跃返回 `401 AUTH_UNAUTHORIZED`），避免被踢下线设备在残余窗口内继续以登录态恢复会话。
- 禁用/软删除用户/管理员重置他人密码：显式吊销该用户全部 session（软删除不触发外键 `ON DELETE CASCADE`）；若存在物理清理，再由外键级联清理 `user_sessions`。
- **管理端写端点活跃态守卫与提权/自我保护**：所有管理端写端点——包括用户管理（`POST /api/v1/users`、`PATCH /api/v1/users/:id`、`DELETE /api/v1/users/:id`）、角色与菜单管理（`POST/PATCH/DELETE /api/v1/roles*`、`POST/PUT/PATCH/DELETE /api/v1/menus*`）以及文件管理（`POST /api/v1/files`、`POST /api/v1/files/avatar`、`DELETE /api/v1/files/:id`）——均实时校验操作者账号未软删除（`401`）、处于 `active` 状态（`403 AUTH_ACCOUNT_DISABLED`）且当前 `session_id` 仍活跃未吊销（`401`），防止被禁用或被踢下线的管理员在 Access Token 残余窗口内篡改角色/菜单或上传/删除系统文件。其中用户管理写端点进一步在咨询锁（`usersSuperAdminGuardKey`）串行化事务内通过 `FOR SHARE` 锁定操作者会话并执行提权与自我保护校验：只有当前持有 `super_admin` 角色的操作者可以授予/撤销 `super_admin` 角色，以及编辑、禁用或删除 `super_admin` 账号（否则返回 `403 USERS_SUPER_ADMIN_PROTECTED`）；操作者禁止删除自身、禁用自身或移除自身的 `super_admin` 角色（`409 USERS_SELF_OPERATION_FORBIDDEN`），消除 `POST /api/v1/users` 授予 `super_admin` 时的并发降权 TOCTOU 竞态。
- 会话列表只返回当前用户自己的记录；`id`、IP、UA、最近使用时间、当前设备标记；不返回 token/hash。
- 过期 session 与过期 `refresh_token_history` 由 janitor 按 `auth.session_retention_days`（默认 7 天，`0` 禁用）定期分批清理（启动后经短时错峰延迟立即执行首轮清理，再进入固定周期调度，避免高频滚动发版饿死清理任务；`files` 与 `audit` 后台 janitor 同理）；已吊销会话保留至过期后再清理以维持重放检测。多实例部署时各 janitor 经 PostgreSQL 会话级咨询锁保证同一时刻至多一个实例执行（不重叠，但每个实例按自身周期各自尝试，清理任务均幂等）。

## 4. 登录、Setup 与登出

- 登录支持用户名或邮箱；两者都做大小写不敏感归一化。
- 失败统一返回 `AUTH_INVALID_CREDENTIALS`，不区分“用户不存在/密码错误”。
- 禁用账号返回 `403 AUTH_ACCOUNT_DISABLED`；该提示会暴露账号状态，是后台系统的明确取舍。
- 登录成功更新 `last_login_at`，写成功/失败审计（失败时 `actor_id` 可空，记录尝试的用户名，不记录密码）。
- Setup 仅未初始化时可用；并发提交必须由数据库咨询锁 + `users == 0` 检查保证只有一次成功。
- **Setup 初始化方式**：Web `/setup` 向导免令牌极简填表（仅接收管理员账号信息，受咨询锁 + `users == 0` 事务校验 + 限流保护，初始化完成后永久拒绝）；公网/容器自动化部署支持通过环境变量（`TIANSHU_ADMIN_USERNAME`、`TIANSHU_ADMIN_EMAIL`、`TIANSHU_ADMIN_PASSWORD`、可选 `TIANSHU_ADMIN_DISPLAY_NAME`）在启动期无人值守自动创建首个超级管理员，直接消除公网首启暴露窗口。
- Setup 成功后 `/setup/init` 永久拒绝；前端 `/setup` 重定向。
- 登出即使后端调用失败，前端也必须清本地会话；后端失败只记日志/提示，不阻止用户离开。
- 不提供注册、社交登录、OTP、忘记密码，除非 PRD 明确加入。

## 5. CSRF、CORS 与 Cookie

- Refresh/Logout 使用 Cookie，必须校验 `Origin`（或 `Referer`）在白名单内；SameSite=Lax 不能替代 Origin 校验。
- CORS 使用精确 origin 白名单 + `Access-Control-Allow-Credentials: true`；禁止 `*` 与 credentials 组合。
- 暴露 `X-Request-Id`、`Retry-After` 与 `Content-Disposition`（供前端读取请求追踪 ID、429 退避窗口与下载文件名）；允许 `Authorization`、`Content-Type`、`Accept-Language`、`X-Request-Id` 请求头。
- 生产前后端同源（Go embed），通常不需要 CORS；开发环境通过 Vite proxy 也可避开跨域。CORS 只作为显式配置能力保留。
- Cookie 不使用 `__Host-` 前缀时，Path 必须固定 `/api/v1/auth`；不要给 Cookie 设置过宽的 Domain。
- 禁止把 Refresh Token 放在响应体、URL 或前端可读存储。

## 6. 限流与暴力破解

基线（可配置，按部署规模调整）：

| 端点                 | 限制                             |
| -------------------- | -------------------------------- |
| `POST /auth/login`   | 5 次/分钟/IP（`auth.login_rate_limit`，最小 1）+ 10 次/分钟/用户名 |
| `POST /auth/refresh` | 30 次/分钟/IP（`auth.refresh_rate_limit`，最小 1） |
| `POST /auth/logout`  | 30 次/分钟/IP（`auth.logout_rate_limit`，最小 1） |
| `POST /setup/init`   | 5 次/分钟/IP（`server.setup_rate_limit`，最小 1） |
| `PUT /profile/password` | 5 次/分钟/用户（`server.password_change_rate_limit`，最小 1） |
| 文件上传             | 20 次/分钟/用户（`storage.upload_rate_limit`，最小 1） |
| 全局 API             | 按 IP（公开路由）/用户（已认证路由）固定窗口计数（经 `platform/cache`，redis 驱动下多实例共享），通过 `server.api_rate_limit` 配置（默认 300 次/分钟，`0` 禁用） |

- 非文件上传 API 请求体大小受 `server.max_request_body_bytes`（默认 1 MiB，`0` 禁用）保护，超限返回 `413 PAYLOAD_TOO_LARGE`。

- 超限返回 `429 RATE_LIMITED` + `Retry-After`。
- 所有限流计数与软冷却均存于 `platform/cache`：`memory` 驱动下按单进程计数（权限缓存、限流/冷却/真实账号登录计数、未知标识登录探测计数分别使用独立的有界内存实例：权限缓存抖动或随机用户名喷射都不会 LRU 挤掉真实账号的安全计数器），`redis` 驱动下为全部实例共享的全局预算（原子 `INCR`，阈值跨实例精确）。共享存储运行期不可用时限流**放行（fail-open）**并记 Warn 日志，权限校验回落 PostgreSQL，`/readyz` 仅将 `redis` 作为参考项上报（不置 503），保证 Redis 故障不致整站不可用；Redis 客户端采用短超时与单次重试以限制故障期附加延迟。启动期 Redis 不可达则直接失败（尽早暴露地址/凭据错误）。
- 限流键要兼容反向代理：只信任配置的 `trusted_proxies`，从可信 `X-Forwarded-For` 取客户端 IP。
- **账号锁定与软冷却**：MVP 不做永久账号锁定，不因登录失败改写 `users.status = 'disabled'`（防止攻击者针对已知用户名锁死管理员）；在双维度限流之上，通过 `platform/cache` 叠加短时自动过期软冷却（同一 `(IP, 账号)` 或单账号连续失败达到阈值，默认 10 次，触发 15 分钟自动过期冷却，返回 `429 RATE_LIMITED` + `Retry-After`）。“连续失败”按滑动窗口计数：每次失败都把 15 分钟窗口顺延（`IncrSliding`），间隔慢速爆破只要两次失败相距不足 15 分钟就持续累计；成功登录清零。

## 7. 文件上传与下载

- 大小上限：通用文件默认 **10 MiB**（可配置），头像上传默认 **2 MiB**；Nginx/Go body limit 与应用限制保持一致。
- 先按内容嗅探（前 512 字节）判断 MIME，再校验扩展名与白名单，不能只信客户端 `Content-Type`：
  - 允许图片：`image/jpeg`、`image/png`、`image/webp`、`image/gif`（**显式禁止 `image/svg+xml`**，防止内联脚本 XSS）；
  - 允许文档：`application/pdf`、`text/plain`、`text/csv`、`docx`/`xlsx`/`pptx`（均强制 `Content-Disposition: attachment` 下载，不内联渲染）；
  - 其余类型默认拒绝，支持通过配置扩展白名单。
- 文件名只用于展示；存储 key 用 UUID，禁止路径拼接和 `..`。
- 图片 re-encode：头像上传使用纯 Go 图片库执行 re-encode（缩放至合理尺寸上限如 512×512 并剥离 EXIF/GPS 元数据）；通用文件模块图片 MVP 不做强制 re-encode，依靠白名单、`nosniff`、禁用 SVG 内联与签名 URL 防护。
- 响应头 `X-Content-Type-Options: nosniff`；不要对用户上传内容执行脚本。
- 文件内容访问优先短时签名 URL；若走 Bearer `/content`，前端用 fetch+Blob，禁止把 Token 拼进 URL。签名 URL 的 token 属于 bearer 凭证，访问/Recovery 日志只记录路由模板（如 `/api/v1/files/signed/:token`），不得记录完整路径；生产建议通过 `storage.signed_url_secret` 使用独立密钥，留空时回落 `auth.jwt_secret`。
- 上传采用 pending/ready 状态或补偿清理，避免存储成功、DB 失败留下孤儿对象；删除时同样处理双写失败。
- 头像资产按 `purpose = 'avatar'` 与通用文件管理隔离（`GET/DELETE /api/v1/files*` 仅作用于 `purpose = 'general'`，对头像返回 `404 FILES_NOT_FOUND`）；更换/清空头像或软删除用户时，由 `account` 同事务调用 `files.ScheduleAvatarDelete` 将旧头像标为 `deleting` 交由 Janitor 异步回收。
- 病毒扫描、图片压缩是可选增强，不作为 MVP 阻塞项。

## 8. 审计与日志

- 审计记录登录成功/失败、登出、Setup、用户/角色写操作、改密、文件上传/删除等关键事件。
- **`account` 模块认证/会话审计动作清单**（已发布，`auth.*`/`profile.*` 动作名称保持不变，供审计检索/告警下游消费）：`auth.login`（成功与失败，失败 `status=failure` 且 `metadata.reason` 取值 `invalid_credentials`/`account_disabled`/`rate_limited`）、`auth.logout`（成功）、`auth.refresh`（仅在账号被禁用的刷新失败时写入，`metadata.reason=account_disabled`）、`auth.refresh_replay`（检测到超出宽限期的令牌重放并吊销会话时写入）、`profile.session_revoke`（主动下线指定非当前会话）、`profile.sessions_revoke_others`（批量下线其余活跃会话）。新增或改名须同轮次更新本清单。
- 字段至少：`actor_id`、`actor_username`、`action`、`resource`、`resource_id`、`status`、`ip_address`、`user_agent`、`request_id`、`metadata`。
- `actor_id` 不要用 `ON DELETE CASCADE`；用 `SET NULL` 或干脆不加 FK，保留 `actor_username` 快照。
- 审计日志只读；不提供修改/删除 API。
- metadata 禁止写入密码、token、Cookie、密钥、完整请求体；敏感字段统一 redact。
- 日志使用 `slog` 结构化字段；不打印 Authorization、Cookie、密码、Refresh Token。
- 审计/日志保留策略：默认保留 **180 天**（配置项 `audit.retention_days`，`0` 表示不自动清理），MVP 由 janitor 按批次删除（如每批 5000 行，避免长事务锁表）；MVP 不做表分区，当单表接近千万级或有按月归档诉求时再迁至按 `created_at` 月范围分区。

## 9. 配置、代理与传输

- 生产禁止默认 JWT Secret、默认 DB 密码、默认 MinIO/Redis 凭据；启动校验失败即退出。`cache.driver=redis` 时生产必须配置强 `cache.redis_password`（Redis 承载权限缓存与防爆破计数，未鉴权写入即可提权或解除冷却）；托管 Redis 可用 `redis_username`（ACL）与 `redis_tls = true`；建议为 Tianshu 使用独立 Redis 或设置 `maxmemory-policy noeviction`，避免安全计数器被淘汰。
- 密钥只从环境变量/密钥管理注入；`config.local.toml`、`.env` 不入库。
- 生产启用 TLS；Go 前面有 Nginx/负载均衡时，配置 `trusted_proxies` 与 `X-Forwarded-Proto`，Cookie `Secure` 才能正确工作。
- 数据库/Redis/MinIO 不暴露公网；生产 compose 只暴露 app/Nginx 端口。
- 安全响应头：`X-Content-Type-Options: nosniff`、`X-Frame-Options: DENY`、`Referrer-Policy`、`Permissions-Policy`、CSP、HSTS（TLS 层）。
- CSP 不允许 `unsafe-eval`；如主题脚本必须内联，使用 nonce/hash。
- 依赖安全：CI 跑 `govulncheck`、`golangci-lint`、`pnpm audit`；升级依赖单独提交。
