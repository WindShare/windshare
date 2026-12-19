# 限制与凭据吊销同步重构执行计划

## 1. 背景与根因

当前 `network-authority` 与 `relay-native` 将两类语义完全不同的访问限制强行合并在同一份全局状态（`restriction/*`、单一 `restriction-version`、严格同版本全量分页快照）中：

| 维度 | 管理员治理封禁（`Account` / `Share`） | 用户设备凭据吊销（`Credential`） |
|---|---|---|
| 操作者 | 管理员 | 任意普通用户（多租户） |
| 变更性质 | 可逆（封禁 / 解封） | 不可逆（单向追加） |
| 规模特征 | 低基数 | 随使用历史持续增长 |

由此导致的核心缺陷（对应现有源码）：

1. **无限速写入 + 永久膨胀**：
   - `POST /v1/accounts/credentials/revoke`（`relay-rust/crates/network-authority/src/host/routes.rs`、`accounts.rs`）是权威端唯一缺少限流的用户写入口；且重复吊销仍无条件覆写 `credential/<digest>`。
   - 每次吊销写入一条永不过期的 `restriction/credential/<id>` 并递增全局 `restriction-version`（`restriction_store.rs`）；管理员 `Block` / `blocks()` 不可见也无法清理。
2. **跨页 `Superseded` 活锁与治理饥饿**：
   - 节点按 `PAGE_ENTRIES = 1024` 分页拉取严格同版本快照，条目超过 1,024 后，任何新吊销都会触发 `PageResult::Superseded`。
   - `relay-rust/crates/relay-native/src/node/usage/restriction_sync.rs` 在外层处理 `Superseded` 与内层 `retry_page` 每页 HTTP 200 成功时都会调用 `backoff.reset()`，导致节点零退避重头循环拉页，新下发的管理员封禁持续饿死。
   - 单纯给 `Credential` 加 24h TTL 与 `/revoke` 限流无法根治：现有登录限流允许单源 1 次/分钟（1,440/天 > 1,024）、全局 1 次/秒（86,400/天），24h 窗口内仍可击穿单页触发跨页饥饿。
3. **单例 DO 争用与节点存储放大**：
   - 全网请求串行进入单例 DO（`network-authority-v1`）的 `transactionSync`（`host/edge.rs`、`host/mod.rs`），高频全量扫页 + JSON 解码 + Ed25519 签名会直接阻塞 `/v1/accounts/ticket` 与 `/v1/node/usage`（在 Free Tier 下也易打穿 500 万行/天读限额）。
   - 节点侧 `relay-rust/crates/relay-native/src/storage/access_control.rs` 每次更新都将整份 `Restrictions` 序列化为单行大 JSON 全量覆写；单纯改增量协议而不做有界回收与按行存储，仍会造成权威端、节点内存与磁盘无限增长。
4. **管理台版本号语义污染**：
   - `account_admin.rs` 与 `consoles/network/accounts.tsx` 依赖 `restriction_version` 判断管理台封禁视图是否过期，每次普通用户吊销设备都会误触发 stale 状态。

## 2. 约束与边界

必须保持不变的既有行为：

- **单设备精准吊销**：撤销某设备凭据仅中断该设备的票据签发、新注册、`RESUME` 与在途官方中继分享，不波及同账号兄弟设备与无人值守服务器。
- **高频路径零新增远程查询**：新分享注册、`RESUME`、转发、票据刷新 `/v1/accounts/ticket`、每分钟心跳保持纯本地判断与现有开销。
- **权威端永久失效与重试幂等**：`credential.revoked = true` 永久有效、跨天不重置；客户端对已吊销凭据重试仍幂等返回成功且不产生写入或推进水位。
- **已有分享生命周期一致**：中继上 `State::Published` 无绝对超时且 `RESUME` 不重验票（`relay-core/src/access/mod.rs`、`lifecycle/mod.rs`），即使节点与权威长期断联，恢复后仍须准确切断已吊销凭据的常驻分享。
- **故障恢复快速追平**：保留 5xx 退避期间收到新 `Status` 立即唤醒的能力。

明确不做：

- 不以“账号级吊销代次 / 时间戳”替代单凭据吊销。
- 不在缺少设备管理列表与 `last_used_at` 的情况下硬加单账号活跃凭据上限（且无法防住 `login → revoke` 循环）。

## 3. 目标设计

### 3.1 领域拆分：双独立同步流

将限制机制拆分为两个正交子域，由中继本地访问控制层在最终判断处合并生效：

1. **治理封禁（`Blocks`：`Account` / `Share`）**
   - 仅管理员通过 `/v1/admin/blocks` 写入，维护独立水位 `block_version`，沿用版本快照分页模型。
   - Pre-v1.0 无历史兼容负担，彻底统一命名与路由：节点同步接口直接重命名为 `/v1/node/blocks`（配独立 `BLOCKS_REQUEST_DOMAIN` / `BLOCKS_RESPONSE_DOMAIN`），`account_admin.rs`、`host/routes.rs`（`GET /v1/admin/blocks?version=...`）、管理台 `blocks()` 与 `consoles/network` 统一绑定 `block_version`。
   - 节点同步端拆分为独立通道与状态：
     - 将「单页网络/HTTP 失败退避」与「整轮连续 `Superseded` 争用退避」拆为独立状态：偶发首次 `Superseded` 立即追平，连续第 2 次起指数退避（带上限与抖动），不被单页 HTTP 200 重置；争用退避睡眠期间（以及 HTTP `400 Rejected` / `429 RateLimited` 退避期间）收到 `Status` 广播更高 `block_version` 时仅更新 `target` 而不重置退避（HTTP 5xx 退避收到 `authority_recoveries` 立即唤醒的能力保持独立）；
     - `block_sync` 与 `revocation_sync` 使用各自独立的 `watch` 信令通道，以枚举 `SyncTarget { Enrolled(u64), Retired }` 显式表达在网与退役状态（彻底消除跨流伪唤醒与水位 `== 0` 语义重载）。

2. **凭据吊销（`Revocations`：`Credential`）**
   - **权威端永久事实**：`credential/<digest>.revoked = true` 永不删除。
   - **权威端有界增量日志**：
     - 存储在 `authority_records` 下，主键 `revocation/{seq:020}`（利用 `WITHOUT ROWID` 主键聚类特性，增量范围读取与头部过期清理均走纯主键 B-tree 扫描，无需新增二级索引）。
     - 单行元数据 `revocation-meta`：`{ head_seq, floor_seq, max_expiry, next_expiry: Option<u64> }`（合并单行减少 DO 读写次数，并缓存队头最早过期时间）。
     - 保留期常量 `REVOCATION_RETENTION = 48h`（远大于 `TICKET_LIFETIME = 12h` + `CLOCK_SKEW = 5m`），每条写入记录取 `expires_at = max_expiry.max(now + REVOCATION_RETENTION)` 保证 `expires_at` 随 `seq` 单调非减。
     - 有界回收：仅当 `next_expiry.is_some_and(|at| at <= now)` 时才触发头部扫描（未到期或空日志时写入与定时任务均零范围扫描）；触发时按主键顺序扫描 `LIMIT (batch + 1)`，通过 `Store::delete_range` 单条 SQL 主键范围删除 `expires_at <= now` 的前缀记录（避免循环 FFI `delete()`；写入路径 `batch = 64`，每小时 `#[event(scheduled)]` 维护任务中 `batch = 2048`），同步推进 `floor_seq` 并用首个剩余行刷新 `next_expiry`（全部清完则置 `None`）。定时调度顶层明确拆分为「目录续期」与「吊销日志回收」（经独立 `/internal/*` DO 路由触发，复用例行外网 404 拦截），不隐式耦合进 `fleet::tick` 内部。
   - **线协议与 `Gap` 精准兜底**：
     - `ReportResult::Status` 携带 `sync: Option<SyncWatermarks>`（在网节点返回 `Some(SyncWatermarks { block_version, revocation_seq })`，退役节点返回 `None`，从线协议层使“退役却带非零水位”不可表示），同时将 `usage::RESPONSE_DOMAIN` 升级至 `v4` 使新旧协议错配快速失败。
     - 新增 `/v1/node/revocations` 签名接口，外层沿用 `{ id, node, issuer, body: RevocationBody }` 信封结构，请求体以枚举建模使非法状态不可表示：
       - `RevocationBody::Pull { since_seq }`：
         - 当 `since_seq >= floor_seq`：返回 `RevocationResult::Page { entries: Vec<RevokedCredential { seq, credential, expires_at }>, more }`。节点以 `local_seq` 为下界校验 `seq` 严格递增（保证 `entries[0].seq > local_seq`）、`credential != [0; 16]`、`entries.len() <= PAGE_ENTRIES`、拒绝 `more && entries.len() != PAGE_ENTRIES` 或 `target > local_seq` 时的空页（异常响应按瞬态退避），**每拉完一页在单事务内原子落盘并推进 `local_revocation_seq`，随即按需唤醒 Actor 触发 `enforce_access()`**，无 `Superseded`、严格单调推进。错误退避睡眠期间若 `Status` 广播更高 `revocation_seq`，仅更新 `target` 而不提前唤醒或重置退避（仅 `authority_recoveries` 针对非 `Rejected` 错误或 `Retired` 提前唤醒）。
         - 当 `since_seq < floor_seq`：返回 `RevocationResult::Gap { floor_seq, head_seq }`（节点校验 `floor_seq > local_seq` 且 `head_seq >= floor_seq`）。
       - `RevocationBody::Check { credentials }`（单次上限 `STATUS_BATCH_ENTRIES = 1024`，严格覆盖 `MAX_RESIDENT_SHARES = 1024`；权威端仿照 `EntitlementLookup` 校验非空、非零且严格递增去重；节点端校验响应严格有序且为请求集子集）：权威端按 `credential-id/<id>` → `credential/<digest>.revoked` 点查永久表（不存在的 `credential-id` 静默视为未吊销），返回 `RevocationResult::Checked { revoked }`。
     - 节点处理 `Gap`：
       - 若本节点当前无该 `issuer` 的常驻官方票据分享（含全新加入节点）→ 直接将游标原子推进至 `floor_seq` 并更新 `target = target.max(head_seq)`，随即增量拉取 `floor_seq..head_seq` 覆盖在途未过期票据，不重放历史。
       - 若本节点存在该 `issuer` 的常驻分享（节点与权威断联超过 `REVOCATION_RETENTION` 的边缘场景）→ 合并 `store.resident_inventory()` 与内存 `state.residents` 提取去重排序后的 `CredentialId` 列表（过滤 `[0; 16]` 及本机 `device_login` 生成的 `BoundAccount` 凭据），按 `STATUS_BATCH_ENTRIES` 分片调用 `Check`（绝不静默截断）；全部批次成功后将返回的已吊销凭据与游标 `floor_seq` 在单事务内原子写入本地、更新 `target = target.max(head_seq)` 并按需唤醒 Actor 切断分享，再继续增量拉取 `floor_seq..head_seq`。

### 3.2 中继本地增量存储与防竞态清理

- Pre-v1.0 无历史兼容负担，将 `relay-native/src/storage.rs` 的 `SCHEMA_VERSION` 升至 `8`（清理过时的 v6 迁移逻辑与对应旧迁移测试），将 `access_restrictions` 替换为：
  - `access_blocks(issuer BLOB PRIMARY KEY, version BLOB NOT NULL, body BLOB NOT NULL) STRICT`（仅存 `Account` / `Share` 小快照）。
  - `access_revocation_cursors(issuer BLOB PRIMARY KEY, seq BLOB NOT NULL) STRICT, WITHOUT ROWID`（记录已持久化游标，8 字节大端 `u64`）。
  - `access_revocations(issuer BLOB NOT NULL, credential BLOB NOT NULL, expires_at BLOB NOT NULL CHECK(length(expires_at) = 8), PRIMARY KEY (issuer, credential)) STRICT, WITHOUT ROWID`（8 字节大端 `u64`，与 `access_quotas` 保持一致；清理走内存预筛 + 主键精确删除，无需额外 `expires_at` 二级索引），按页与游标在单事务内原子增量写入，消除整包 JSON 覆写。
- 写入本地吊销时，截止时间取 `local_expires_at = entry.expires_at.max(now + SENDER_GRACE + LOCAL_REVOCATION_GRACE_MARGIN)`（如 `+ 5min`）；`Check` 命中的旧凭据直接使用 `now + SENDER_GRACE + LOCAL_REVOCATION_GRACE_MARGIN`（冲突更新取 `MAX(expires_at, excluded.expires_at)`）。
- 同步热路径与锁争用保护：
  - **`persist_generation` 读锁短路**：若内存已安装同代或更高 `generation`，跳过 `spawn_blocking` 与 `node.lock_control()`，避免多页追平时争抢 `egress::refill_budgets` 的控制锁；
  - **独立吊销互斥锁**：`sync_revocations` 与 `prune_revocations` 共用独立的轻量吊销写互斥锁串行化「SQLite 落盘/删除 + 内存状态更新」，不争用 `node.lock_control()`；
  - **按需唤醒 Actor**：`apply_revocations` 在持有 `state` 写锁时检查新写入的吊销凭据是否命中 `state.residents`，仅在确实影响常驻分享时才递增 `self.changes` 唤醒 Actor（避免全网无关吊销引发最多 1,024 个转发 Actor 惊群；新 `REGISTER` 直接读 `state.revocations`，不依赖 `changes`）。
- 在现有每分钟 `finish_housekeeping`（`node/usage/reporting.rs` 清理 `quotas` 处）同步清理内存与 SQLite 中 `local_expires_at <= now` 的吊销记录：
  - **快路径预筛 + 锁内复算精确主键删除**：先在锁外检查内存是否存在 `local_expires_at <= now` 的项（常态无过期项时直接返回，连 `store.resident_inventory()` 都无需克隆），若有再筛出不在 `resident_inventory ∪ state.residents` 保护集内的候选；若为空则跳过 `spawn_blocking` 与 SQLite 锁；非空则进入 `spawn_blocking` **获取独立吊销互斥锁后重新基于保护集计算待删项**，在单事务内执行带过期保护条件的主键精确删除（`WHERE issuer=?1 AND credential=?2 AND expires_at <= ?3`），并同步仅移除内存中仍满足 `local_expires_at <= now` 的项，杜绝锁外预筛与并发续期之间的 TOCTOU 竞态。
- **防崩溃竞态与热路径不变量**：
  - 启动 `access_control::restore()` **不无条件清理**过期吊销（统一交由 `finish_housekeeping` 带保护集回收），确保即便节点收到吊销后尚未落盘 `Grace` 即断电、重启滞后超过保留期，也不会提前清除仍需拦截的吊销项；
  - `denial_reason` 仅按集合成员判断、不读取系统时钟，同时保障 `SENDER_GRACE` 拦截语义与转发热路径零时钟开销。

### 3.3 `/v1/accounts/credentials/revoke` 入口加固

- 在 `host/routes.rs` 为 `Revoke` 补齐 `#[serde(deny_unknown_fields)]`，并在 `accounts.rs::revoke_credential` 中接入 `admission.rs` 的 `throttle_all` 三层限流（`Source` / `Account` / `Global`；单源/单账号可设如 `burst: 10, refill_seconds: 60` 对齐登录突发容量，避免正常用户批量清理多台设备时误撞限流，`Global` 维持如 `burst: 60, refill_seconds: 1`）：
  1. 先 `check_throttle(Source)`；
  2. 凭据认证失败或目标非法/非本账号时，仅扣 `Source` 桶；
  3. 鉴权与归属校验通过后，**先检查 `if credential.revoked { return Ok(()); }`**，幂等短路，确保重试零写盘、不消耗限流额度、不追加日志、不推进 `head_seq`（有意保持“应用层限写不限只读幂等”，与 `/v1/accounts/ticket` 一致，纯读洪泛交由边缘限流兜底）；
  4. 确认凭据当前仍活跃后再执行 `throttle_all([Source, Account, Global])`，更新 `credential.revoked = true` 并写入吊销日志。

## 4. 实施步骤

### Step 1：共享协议与领域类型（`relay-rust/crates/relay-access`）
- 拆分为 `src/blocks.rs` 与 `src/revocations.rs`（兼顾领域清晰与 `sloc-guard` 单文件行数上限）：
  - `BlockEntry`（`Account` / `Share`）、`Blocks`（`version`, `accounts`, `shares`）、快照分页请求/响应类型与独立域分离常量 `BLOCKS_REQUEST_DOMAIN` / `BLOCKS_RESPONSE_DOMAIN`；
  - `RevokedCredential { seq, credential, expires_at }`、`RevocationRequest { id, node, issuer, body }`、`RevocationBody`（`Pull` / `Check`，含 `Check` 规范校验）、`RevocationResult`（`Page` / `Gap` / `Checked`）、独立域分离常量 `REVOCATIONS_REQUEST_DOMAIN` / `REVOCATIONS_RESPONSE_DOMAIN`。
- 更新 `src/usage.rs`：`ReportResult::Status` 改为携带 `sync: Option<SyncWatermarks>`（`{ block_version, revocation_seq }`，退役节点为 `None`），同步将 `RESPONSE_DOMAIN` 升级为 `v4`。
- 更新 `blocks_tests.rs` / `revocations_tests.rs` / `usage_tests.rs`。

### Step 2：权威端存储、限流与路由（`relay-rust/crates/network-authority`）
- 扩展 `store.rs` / `host/storage.rs`（及测试 `Memory`，`delete_range` 防护 `start > end`）：新增单条 SQL 的主键范围删除原语 `delete_range(start_inclusive, end_inclusive)`。
- 拆分 `restriction_store.rs` 为 `block_store.rs`（`block-version` + `block/`）与 `revocation_store.rs`（`revocation/{seq:020}`、单行 `revocation-meta`、基于 `next_expiry.is_some_and(|at| at <= now)` + `delete_range` 的有界头部清理、增量分页、`Check` 点查；注意 `network-authority/src/` 非测试文件数靠近 `sloc-guard` 20 上限，必要时归入子模块目录）。
- 重构 `accounts.rs::revoke_credential`：接入三层限流（从 `host/routes.rs` 传入 `&source`，`Revoke` 补 `deny_unknown_fields`）、补齐失败仅扣 `Source` 桶与 `throttle_all` 前的 `if credential.revoked` 幂等短路；认证路径 `accounts.rs::authenticate` 直接依赖 `credential.revoked` 而不再查广播表。
- 更新 `usage.rs`、`host/routes.rs` 与 `host/edge.rs`：
  - `Status` 在网节点下发 `sync: Some(SyncWatermarks { block_version, revocation_seq })`，退役节点下发 `sync: None`；
  - 将节点快照路由重命名为 `/v1/node/blocks` 并新增 `/v1/node/revocations`（同步在 `host/edge.rs` 放行非 JSON 二进制签名体，与 `/v1/node/usage` 一致）；
  - `host/routes.rs` 中 `GET /v1/admin/blocks?version=...` 改为比对 `block_version()`。
- 将 `#[event(scheduled)]` 维护入口（`host/fleet/mod.rs` 等）清晰拆分为「目录续期」与「有界吊销日志回收（`batch = 2048`，经 `/internal/*` DO 路由执行并补进 `tests/password-edge.test.mjs` 外网 404 探测）」。
- 更新 `governance.rs`、`account_admin.rs`（`AccountDetails.block_version`）以及 Miniflare 集成测试 `tests/worker.mjs`。

### Step 3：中继端存储、访问控制与双流同步（`relay-rust/crates/relay-native`）
- 升级 `storage.rs`（`SCHEMA_VERSION = 8`，移除过时的 v6 迁移代码与 `quota_migration_tests.rs`）与 `storage/access_control.rs`（吊销存储可拆至 `storage/access_control/revocations.rs` 与 `quotas.rs` 并列）：落地 `access_blocks`、`access_revocations`、`access_revocation_cursors`（大端 8 字节 `u64` + `WITHOUT ROWID`），实现单事务逐页/游标原子写入与带 `expires_at <= ?` 条件的精确主键批量删除，`restore()` 不盲删过期吊销。
- 更新 `node/access/mod.rs`、`control.rs`、`admission.rs`：
  - 内存状态拆分为 `blocks: BTreeMap<Issuer, Blocks>` 与 `revocations: BTreeMap<Issuer, RevocationState>`；
  - `denial_reason` 统一检查 `blocks` 与 `revocations`（无时钟读取）；
  - `apply_revocations` 仅在命中 `state.residents` 时递增 `self.changes` 唤醒 Actor；
  - 新增 `resident_credentials(issuer, durable)`（过滤 `[0; 16]` 及本机 `BoundAccount`）、`has_expired_revocations(now)`、`expired_unprotected_revocations(now, protected)` 与 `prune_revocations`。
- 拆分并更新 `node/usage/outbox.rs`、`backoff.rs`、`reporting.rs`（留意 `reporting.rs` 的 700 SLOC 上限）、`block_sync.rs`、`revocation_sync.rs`：
  - `reporting.rs` 拆出独立 `watch` 通道分别驱动 `block_sync` 与 `revocation_sync`，通过 `SyncTarget { Enrolled(u64), Retired }` 显式传递在网水位与退役状态；`persist_generation` 经内存读锁跳过已安装同代 `generation`；
  - `block_sync.rs` 切至 `/v1/node/blocks` 并修复 `Superseded` 退避被 `retry_page` / `Status` 误重置的问题（拆离独立争用退避器，且 `400/429` 退避不被新 `block_version` 重置）；
  - `revocation_sync.rs` 实现增量拉页（校验 `entries[0].seq > local_seq`、严格递增、非零凭据与非空页）→ 经独立吊销互斥锁单事务落盘并按需唤醒 Actor 断开违规分享；错误退避期间收到更高 `revocation_seq` 仅更新 `target` 而不提前唤醒或重置退避；遇到 `Gap` 时先按 `STATUS_BATCH_ENTRIES` 分片对常驻官方票据凭据执行 `Check`（并校验有序子集响应）再原子跳至 `floor_seq`、更新 `target = target.max(head_seq)` 增量追平；
  - 在 `finish_housekeeping` 中先经内存快路径预筛，非空时再在独立吊销互斥锁内复算待删项并执行带 `expires_at <= ?` 的 SQLite 精确删除与内存清理。

### Step 4：管理台适配（`consoles/network`）
- 同步将 `AccountDetails.restriction_version` 更新为 `block_version`，更新 `consoles/network/model.ts`、`accounts.tsx`（及 `App.tsx` 注释）并重新构建嵌入资源 `console-dist`。

### Step 5：结构化可观测性埋点
- 权威端：`credential_revoked`（带 `seq`、`expires_at`）、`revocation_log_pruned`（带 `deleted`、`floor_seq`）、`revocation_check_served`（带 `node`、`requested`、`revoked`）。
- 中继端：`block_sync_superseded_backoff`（带 `issuer`、`target_version`、`attempt`、`retry_in_secs`）、`revocation_page_applied`（带 `issuer`、`from_seq`、`to_seq`、`count`、`woke_actors`）、`revocation_gap_detected`（带 `issuer`、`local_seq`、`floor_seq`、`resident_credentials`、`revoked_found`）、`local_revocations_pruned`（带 `pruned`、`protected`）。

## 5. 重点测试场景

- **权威端（`network-authority`）**：
  - `/revoke` 三层限流（源 / 账号 / 全局）、认证失败仅消耗源桶、重复吊销同一凭据（含日志过期清理后重放）在 `throttle_all` 前幂等短路且真正零写盘、不扣限流桶、不推进 `seq`。
  - 用户吊销凭据不改变 `block_version`（且 `GET /v1/admin/blocks?version=...` 仍命中无变更短路）；管理员封禁/解封不改变 `revocation_seq`。
  - 跨天后旧凭据 `refresh` 仍永久被拒，兄弟凭据正常。
  - `revocation/*` 空日志及未到期时跳过扫描；超保留期后随写路径与定时维护任务经 `delete_range` 有界清理并推进 `floor_seq`、`next_expiry`；`since_seq < floor_seq` 返回 `Gap`，`Check` 校验非法/乱序/重复输入、对未知 `credential-id` 静默视为未吊销并精准命中历史永久吊销；`Status` 在网节点（含 `Disabled` 且水位 `0`）返回 `sync: Some(...)`、退役节点返回 `sync: None`。
  - Miniflare 集成测试 `tests/worker.mjs` 与 `tests/password-edge.test.mjs` 覆盖 `/v1/node/blocks`、`/v1/node/revocations`、`AccountDetails.block_version` 及新增 `/internal/*` 外网 404 防护。
- **中继端（`relay-native`）**：
  - `Blocks` 连续 `Superseded` 时，即便第 1 页 HTTP 200 成功、期间收到更高 `block_version` 或 `revocation_seq` 持续增长，第 2 次起仍正常指数退避且不被跨流唤醒；`400/429` 退避不被新 `block_version` 重置；收到故障恢复 `Status` 仍可立即唤醒 HTTP 5xx 退避；节点退役（`SyncTarget::Retired`）显式挂起与重新入网（含水位未涨场景）恢复正常。
  - 吊销超过 1,024 条且同步期间持续新增吊销时，`sync_revocations` 逐页单事务推进游标并即时断开活跃分享，不回滚重拉；错误退避睡眠期间收到更高 `revocation_seq` 仅更新 `target` 而不提前唤醒或重置退避；与本节点常驻分享无关的吊销不惊群唤醒 Actor；同代 `generation` 不重复争抢 `node.lock_control()`；异常空页/`seq <= local_seq`/非单调 `seq`/零凭据/非法 `Gap`/非法 `Checked` 响应正确退避不死循环。
  - `Gap` 场景：全新节点（无常驻分享）跳过历史并更新 `target.max(head_seq)` 直接同步未过期窗口；长断联节点（含常驻凭据超单批分片及 `[0; 16]` / 本机 `BoundAccount` 过滤）通过 `Check` 精准踢断已吊销分享且不误伤正常兄弟设备分享。
  - 本地过期清理与重启恢复：无到期项或仅有受保护到期项均走内存快路径不触碰 SQLite；并发续期的吊销不被 `prune_revocations` 误删（锁内复算 + `expires_at <= ?`）；无引用且过期的吊销从内存与 SQLite 精确清除；仍被常驻/待恢复分享引用的凭据在 `restore()` 与 `SENDER_GRACE` 结束前不被提前清理；重启后游标与未过期吊销完整恢复。
