# 中转 STOP 执行计划

空路由收到合法 STOP 时不创建停止记录。已停止的分享保留 24 小时墓碑，正常分享时长不限，断线恢复宽限期仍为 60 秒。

## 决策依据

STOP 签名能证明分享所有权，但不代表节点已准许该分享占用存储。当前 `Vacant` 也能写入永久墓碑，因此关闭匿名注册仍无法阻止无业务价值的记录累积。空路由不写入可在 Native 侧消除这类记录；Cloudflare 侧保留 WebSocket 接入时的对象身份元数据以维持休眠恢复不变量，且因保留该元数据后单删停止记录几乎不释放 DO SQLite 空间，Cloudflare 侧对空路由与正常墓碑均不设 24 小时闹钟，改由后续访问时懒过期清理，避免为高频正常停止增加无收益的闹钟唤醒成本。24 小时保留期限制正常墓碑的累积时间，无法限制短期写入峰值。

多数分享在一天内结束。中转保留近期的停止提示，放弃永久封存分享 ID 的保证。这样无需引入注册历史凭据，也无需用户停止时重新登录。

`Vacant` 既可能表示从未注册，也可能表示断线恢复宽限期已过。两种情况下，停止后访问链接都可能得到 `NotFound`，墓碑到期后也一样。接收端可能继续重试，无法据此清理未完成的下载；多中转下继续保持全部候选确认已停止才触发停止终态与断点清理，避免单节点异常误伤正常续传。

## 执行步骤

1. **统一停止语义。** 在 `relay-core` 保留签名认证。处理 `STOP`（及管理员 `Terminate`）时，已到期的 `Stopped`、`Grace` 与未认证的过期 `Reserved` 均先按 `now` 过期为 `Vacant`，保留其过期清理副作用而不被 `NotFound` 拒绝覆盖，并跳过停止事务（统一 `ShareLifecycle` 与 `ShareRelay` 边界，不依赖后台定时）。对未过期 `Reserved`、发布中（`Activating`）、在线及未过期 `Grace` 的分享，继续让 STOP 优先，阻止迟到的注册提交；清理完成且终态持久化后才返回 `STOPPED`。
2. **定义到期行为与宿主状态一致性。** 拆分无到期时间的 `PendingStop` 与带绝对 `expires_at` 的 `StoppedShare`，保留期由内核统一定义；首次进入 `StopWork::Commit` 时按值固定 `expires_at`，`Commit` 重试与已落盘 `Stopped` 重启均不续期，`Stopping` 不参与过期。到期后按 `Vacant` 处理，尚未删除的过期 `Stopped` 须在 `restore`、`restore_hibernated`（经显式动作，不依赖 `deadline()`）及任意状态转换时走条件删除，`ShareRelay` 存储队列去重仅合并相邻重复任务以免吞掉后续删除，避免阻塞新注册；重新发布须通过新的注册授权和签名挑战，旧消息不能恢复分享。Native 宿主侧 `actor/access.rs` 的准入预留、驻留同步与启动恢复均须以内核有效生命周期为准（停止中/未过期终态释放时保留在途连接归属），不得将缓存中的过期 `Stopped` 当作终态，防止过期复用绕过配额、误释新预留或丢失归属。
3. **区分发送与接收结果。** `transport/relayv2` 的 `Stop` 返回显式结果区分已撤销（`STOPPED`）与认证后无路由（`NotFound`），并将提交证明前收到的意外 `NotFound` 按协议错误拒绝，同步更新 `connectivity/relayset` 与 `relay-rust/tests/_goclient` 等调用方；`connectivity/relayset` 仅将认证后无路由视为无需清理，保留其他失败。接收端继续区分暂时不可用和已停止，不改变多中转判定与重试窗口；将 Web 端初次连接超时提示（含 `initial-join.ts` 与多语言文案）对齐桌面端（说明分享可能暂不可用或已结束），并去除内部错误文案中的“永久”表述。
4. **回收持久记录与格式升级。** 活跃生命周期截止时间不含墓碑到期时间：Native 端已停分享不占用常驻 Actor（空闲回收不等待 24 小时到期，启动恢复不预加载已停记录），由 `Server::serve` 直接基于 `registry.store` 在后台经 SQLite 到期索引（`UnixMillis` 饱和转 `i64`）分批条件删除匹配记录，不依赖 `Server::configure`；Cloudflare 端不设墓碑闹钟，保留身份和会话元数据，在后续访问恢复或处理事件时懒过期并条件删除匹配的过期终态，防止延迟清理误删新注册。递增 `Record::FORMAT` 与 Native `SCHEMA_VERSION`（预 v1.0 直接升级格式，Native 清库重建，Cloudflare 既有测试部署重建 Worker 而非原地兼容旧记录）。
5. **同步协议与契约。** 更新 `docs/protocol.md`、`docs/威胁模型.md`、客户端接口注释，以及 `core/testvectors/v2-semantics.json` 和对应跨端契约测试：明确 `STOPPED` 确认当前路由已撤销、停止记录仅保留 24 小时，并同步更新 `stoppedTombstoneRetention` 与改写 `permanent-reject-same-instance`（改为保留期内拒绝同实例），消除永久语义残留。
