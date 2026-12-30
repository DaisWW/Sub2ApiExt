# Sub2API Rate Sync

独立的倍率同步服务，不修改 Sub2API 源码或数据库结构。分组 worker 每 60 秒从 Sub2API 的 PostgreSQL 自动发现可用渠道：只有一个可用账号的分组直接继承该账号倍率；多个账号的分组使用成功请求记录维护快慢成本记忆并动态调价。账户 worker 每 60 秒读取可用账号的上游价格并更新账户倍率。两者都通过 Sub2API Admin API 写回。

> 重要：`recharge_discounts` 的值是“充值折扣”，不是最终账户倍率。未列出的域名按 `1.0` 计算，仍会自动同步。例如上游倍率 `0.115`、充值折扣 `0.9`（九折）时，最终写回 `0.1035`（`0.115 × 0.9`）。不能因为配置值为 `0.9` 就直接把账户倍率写成 `0.9`。折扣 `1.0` 不必写入映射。

## 最简配置

默认行为是更新分组倍率。账号 worker 使用同一套探测模板更新账户倍率：

```json
{
  "sync_target": "group",
  "interval": "60s",
  "history_window": "24h",
  "min_history_cost_usd": 0.01
}
```

`sync_target` 可选 `group`（默认）或 `account`。`config.json` 使用 `group`，`account-config.json` 使用 `account`。充值折扣只在账户配置中使用；`recharge_discounts` 只填写需要打折的上游域名。未列出的账号仍自动同步，充值折扣按 `1.0` 计算。新增折扣或修改折扣时只改这个映射，不要再同时维护其他倍率字段。需要保留手动账户倍率的上游填写在账户配置的 `manual_account_base_urls` 中。

账户 worker 的周期是 `60s`（1 分钟）。直接价格、独立用量接口和已启用的共享余额对账只要本轮得到有效的上游倍率，就立即按充值折扣计算并写回，不再等待第二次对账确认。Lucen 和 TokenHorse 的上游倍率在写回前各自乘一次映射中的 `0.9`（覆盖 `lucen.cc`、`xixiapi.io` 和 `ppsubapi.com`）；分组 worker 不会再次乘该充值折扣。

账户模式会先按 `manual_account_base_urls` 保留手动账号倍率，再识别需要共享余额对账的 imageCreater 接口；其余上游仍优先读取上游 `/v1/sub2api/billing` 返回的 `resolved_rate_multiplier`，接口不可用或只返回市场 Key 作用域倍率时，再读取 NewAPI 的价格表和最新计费日志，所有直接倍率都不可用时才读取 `/v1/usage`。只要上游返回的 `actual_cost / cost` 能算出有效正倍率，就作为账户候选倍率，不要求当前本地倍率为 `1.0`、最小成本或最小请求数；最终写回值仍会乘 `recharge_discounts` 中对应的充值折扣。`effective_rate_multiplier` 可能包含峰值时段系数，不用于固化账户倍率。Sub2API 本地 `usage_logs.actual_cost` 是按已保存的分组倍率计算的用户收费，不能用于反推上游账号倍率。

为避免两个机制同时写入，当前所有账户记录的 Sub2API 内置 `upstream_billing_rate_sync_enabled` 已显式设为 `false`；`rate-sync` 是唯一的账户倍率写入方。

每批新增成功请求的实际账号成本比与面板“成本”保持同一口径：

```text
q = SUM(COALESCE(account_stats_cost, total_cost) × 请求记录的 account_rate_multiplier)
    ÷ SUM(total_cost)
```

动态状态同时保存请求发生时的实际账号成本和按账号拆分的基础成本权重。请求成本是主要依据；当前 `accounts.rate_multiplier` 只占目标的 `25%`，用于账号倍率刚变化、尚无足够新请求时提前修正预测。Lucen 的 `0.9` 等充值折扣仍只体现在账号倍率中，分组校准不会再次乘该折扣。

多账号分组每分钟只消费上次水位之后的新请求，并维护两个按标准费用衰减的估计器：近期记忆 `$5`、中期记忆 `$20`。观测目标使用 `90%` 近期成本和 `10%` 中期成本，再混合 `25%` 的当前账号倍率预测；这样能快速跟随综合组的实际路由比例，同时避免单批偶然切流导致倍率完全跳到某个账号。单次发布限制为双向 `0.020`，写入死区为 `max(0.0002, 当前倍率×0.25%)`。

没有新增成功请求且账号倍率未变化时，估计和分组倍率完全冻结，不会因夜间空闲或墙上时间漂移。多账号统计状态首次初始化或状态丢失时，按 `1h`、`6h`、`24h` 顺序选择第一个达到至少 30 次请求且标准费用至少 `$5` 的窗口；初始化后锁定增量记忆，不会因空闲重新切换窗口；三个窗口都不足则保持当前倍率。初始化保存请求成本和账号成本占比，并把两段记忆质量归一化到 `$5/$20`，不会把整段历史消费误当成未来置信度。`history_window` 仅保留给旧数据源的兼容路径。单账号分组仍直接继承账户倍率。

动态状态、每个分组的日志 ID 水位和共享余额基线会持久化到状态卷，容器重启后从原水位继续，不会重复消费历史记录。更新 Admin API 失败时保留待发布目标，下一周期重试；这不会重复更新成本记忆。

账户 worker 的充值折扣和手动维护地址在账户配置中填写：

```json
{
  "manual_account_base_urls": ["https://image.qzcy3.top/api/v1"],
  "recharge_discounts": {
    "lucen.cc": 0.9,
    "xixiapi.io": 0.9,
    "ppsubapi.com": 0.9
  }
}
```

默认情况下，同步器完全使用 Sub2API 中账号的代理绑定：账号配置了有效代理就使用该代理，未配置则直连。同步器每轮从 `accounts.proxy_id` 联表读取 `proxies` 的协议、地址、端口和认证信息，不写死 `7890`、`7897` 等端口。只有确实需要让“未绑定代理的账号”统一走某个代理时，才额外配置全局代理和备用列表：

```json
{
  "proxy_url": "http://host.docker.internal:7897",
  "proxy_fallback_urls": [
    "http://host.docker.internal:7890"
  ]
}
```

`proxy_url` 和 `proxy_fallback_urls` 都是可选的上游取价代理；账号在 Sub2API 中配置的有效代理会优先使用。只有当前代理出现超时、连接拒绝、连接重置或 DNS 等网络错误时，才按备用列表顺序尝试；已收到的 HTTP 401/403/404/429/5xx 不会切换代理重放。代理只影响同步器读取上游价格，不会改变网关实际转发路径。当前实现支持中转站代理表里的 `http`/`https` 代理；若以后要使用 `socks5`，需要单独增加 SOCKS5 transport 支持，不能把 SOCKS 端口当 HTTP 代理填写。

规则如下：

- `recharge_discounts` 未列出的域名按充值折扣 `1.0` 处理，仍进入账户自动同步；折扣 `1.0` 不必写入映射。
- `manual_account_base_urls` 按协议、域名和路径匹配，忽略协议和域名大小写及末尾 `/`。匹配的账号保留 Sub2API 中的手动倍率，不探测上游，也不经 Admin API 写回；未列入的账号继续自动同步。修改后重启账户 worker 生效。
- 同一域名下新增的可用渠道会自动继承该域名充值折扣，因此 Lucen 和 TokenHorse 只需各配置一次 `0.9`。
- 渠道、账号或分组改名不影响同步；内部使用账号 ID 和分组 ID 作为稳定身份。
- 账户 worker 的上游折扣变化时，只需修改账户配置中的 `recharge_discounts`。

账户充值折扣只使用 `recharge_discounts`；使用旧折扣配置时需先将字段手动改为新名称，旧字段不会自动转换。

分组和账户的配置模板都将 `interval` 设为 `60s`。省略 `interval` 或 `dry_run` 时，代码使用以下默认值。

```json
{
  "interval": "300s",
  "dry_run": false
}
```

## 自动发现范围

每个周期会选择同时满足以下条件的绑定：

- 账号为 `active` 且 `schedulable=true`，账号和分组均未删除；
- 分组为 `active`；
- 分组已挂到一个 `active` 渠道。

分组 worker 不限制账号类型，OAuth 和 API Key 账号都参与分组倍率计算，不要求 `base_url` 或 `api_key`，也不解析账号代理。账户 worker 仍只发现具有非空 `base_url` 和 `api_key` 的 API Key 账号，并按账号绑定的代理取价；OAuth 账号保留已配置的账户倍率。

当前用户侧“可用渠道”页面对应的可用绑定会自动发现。分组 worker 处理历史成本；账户 worker 检查上述范围内的可用账号，未配置折扣的上游按 `1.0` 同步。无法匹配价格模板的账号保持当前手动倍率。

新增渠道满足这些条件后，最长一个同步周期会自动纳入，无需修改 JSON 或重新部署。单账号分组直接跟随唯一账号的已保存倍率，不读取历史用量；账号倍率无效时保持当前分组倍率，等待有效的账户倍率，不会回退到上游探测。多账号分组才使用动态快慢记忆，没有足够初始化用量时保持原值等待数据。

## 四套内置价格模板

模板由 Go 代码实现，不再逐渠道配置；仅账户 worker 使用这些模板读取上游价格，分组 worker 不执行上游探测：

1. `sub2api_billing`：读取 `/v1/sub2api/billing` 的 `resolved_rate_multiplier`，直接使用 Sub2API 自动探测并解析的静态倍率；不使用可能包含峰值系数的 `effective_rate_multiplier`。若响应同时标明 `billing_scope=token` 和 `group=market:...`，该倍率未包含市场卖家定价，继续读取 NewAPI 计费证据；识别依据是响应字段，不依赖域名、账户名或倍率是否为 `1.0`。
2. `newapi_pricing` 在需要核账时读取该 Key 的 `/api/log/token`，从最新一条已计费的真实请求日志确定实际价格组。若 `/api/pricing` 包含该价格组，则读取其当前的 `group_ratio`。若公开价格表为空、未列入该价格组或要求网页登录，则读取本轮计费日志的 `other.group_ratio`。
3. `sub2api_usage`：读取 `/v1/usage?days=1`。上游直接倍率不可用时，任一有效的 `actual_cost / cost` 都可作为候选；有新增用量时优先使用新增部分，无新增时使用累计值，不设置最小成本或最小请求数门槛。
4. `imagecreater_balance`：使用渠道 Key 读取 Base URL 下的 `/user/balance`，将 `todayCost` 与本地账号新增请求的 `COALESCE(account_stats_cost, total_cost)` 对账。余额变化与成本增量允许最多 `0.001 USD`、且不超过窗口成本 `1%` 的金额偏差（另容忍 `1e-9 USD` 浮点误差）；超限时日志列出实际差额。同一上游的所有 Key 仍必须返回相同汇总，请求数必须完全一致，且窗口内只能有一个账号产生正标准成本；一次有效对账得到倍率就立即写回，写回失败时保留目标和水位等待重试。充值、调账、跨日、外部请求或多账号混流导致证据不符时会重置基线并跳过，不依赖网页登录态。

账户配置将 `https://image.qzcy3.top/api/v1` 列入 `manual_account_base_urls`，千纸账号由管理员在 Sub2API 中手动维护账户倍率。账户 worker 不再探测该上游的共享余额、不生成预期倍率，也不通过 Admin API 写回这些账号；新状态卷也不会再按旧临时初值预置账户倍率。共享余额无法可靠归属四个并行账号；本地标准费用不含上游扣费，已乘本地倍率的成本也不是独立证据。分组 `55` 仍按已保存的账户倍率和请求成本动态校准；旧状态卷中的一次性分组成本记忆重建标记继续保留。

千纸自动同步需要可持续鉴权、按稳定 Key ID 返回实际定价的只读接口，并以逐请求账单核验。现有网页 `/api/relay/overview` 要求网页登录 JWT，渠道 Key 无权读取。公开版本的用户账单虽有日志 ID，但 Key 归属只有名称，缺少稳定 Key ID、请求 ID 和实际倍率，不能可靠关联本地请求。

千纸[公开计费实现](https://github.com/yxy3635/imageCreater-gptImage2/blob/aab6f26f59f5600c06f9bc2aaaa4192e5770a171/backend/src/main/java/com/qzcy/backend/service/impl/RelayPolicyServiceImpl.java#L336)按 `max(模型基础费用 × 分组倍率, 模型基础费用 × 渠道成本倍率)` 扣费，按次计费和长上下文另有规则，网页价格组倍率不能直接写回。本服务尚未接入千纸独立取价接口；实际部署的 Key 归属、模型基价和扣费口径验证前，继续手动维护，不启用共享余额对账。

账户 worker 每分钟检查一次。对 billing 明确标为 `token` 且分组以 `market:` 开头的市场账号，首次核账或 `accounts.last_used_at` 显示上次成功核账后有新用量时，当轮安排查账。空闲账号在上次成功核账 15 分钟后安排复查。上游其他路径产生的用量可能要等到定期复查才可见。普通 NewAPI 账号仍每轮查账。

`/api/log/token` 的请求时限为 20 秒。收到 HTTP 429 时按 `Retry-After` 等待，支持秒数与 HTTP 日期。有过明确限流的市场账号按域名共享等待时间，到期后每轮最多查一个，先查到期最早的账号，失败后重新排队。普通账号独立等待。等待期间仍检查静态倍率，已有独立用量来源的账号仍可按用量计算。空闲或等待时跳过的账单不作为本轮成功证据。成功核账、排队和重试时间保存在原状态卷，账户凭据变更后重新识别。

上游 billing 明确返回 `GROUP_DELETED` 或 `GROUP_NOT_ALLOWED` 时，保留原倍率并报告分组错误。需在上游恢复分组或授权。普通 403 继续按模板顺序尝试其他来源。

无法匹配模板时保持当前倍率。NewAPI 需要至少一条真实计费记录才能确认价格组。没有有效的实时计费日志和独立用量证据时，禁止从模型覆盖情况猜测价格组，禁止用历史候选或市场 Key 作用域倍率写回。分组 worker 不执行上游取价。

## 一键部署

先启动现有 Sub2API 和 PostgreSQL。Windows 自带的 PowerShell 5.1 即可；如果已安装 PowerShell 7，脚本会优先使用。

Windows 双击或执行：

```bat
deploy.bat
```

仓库根目录的 `一键部署.bat` 会部署本服务和 monitoring；本目录的 `deploy.bat` 只部署 rate-sync。

部署脚本会自动：

1. 发现 Sub2API 的 Docker 网络和 PostgreSQL 连接信息；
2. 构建 `sub2api-ext-rate-sync:local` 镜像；
3. 将 Compose、配置和数据库连接信息安装到 `C:\ProgramData\Sub2API\extensions\rate-sync`；
4. 更新 `sub2api-rate-sync`（分组）和 `sub2api-rate-sync-account`（账户）。

首次安装会优先迁移现有 rate-sync 容器绑定的两个 JSON 配置；没有旧配置时才从 `*.example.json` 创建。以后重新部署会保留 ProgramData 中的真实配置和 Docker 状态卷。容器挂载来自 ProgramData，部署完成后不依赖 Git 工作区。

运行中的同步容器需要读取 Admin API Key、账号、分组和渠道绑定，因此会连接 PostgreSQL。代码只执行查询，部署时通过 `PGOPTIONS` 强制数据库会话只读；倍率更新始终通过 Admin API 完成。Admin API Key 尚未配置时，两个容器都按各自的同步周期重新检查，配置后自动开始同步。完整 API Key 不写入配置、状态文件或日志。

容器健康检查会读取状态卷中的 `.health.json`：缺少 Admin API Key 时报告“等待”并保持进程健康，这只表示服务正在运行，不表示倍率已经同步；成功发现但当前没有可同步绑定时视为空闲健康周期；有 Key 且存在绑定后，只有实际检查、稳定、预览或更新成功的周期才会刷新成功时间。连续失败超过约三个同步周期后，健康检查会返回失败。

同步只调用用量查询、价格表和模型列表等 GET 接口，不会发起模型推理，因此正常情况下不消耗 token 或产生模型调用费用；上游仍可能施加普通接口限流。

## 查看日志

双击：

```bat
view-sync-logs.bat
```

只查看最近 200 行、不持续跟踪：

```bat
view-sync-logs.bat once
```

`docker logs sub2api-rate-sync` 查看分组日志，`docker logs sub2api-rate-sync-account` 查看账户日志。每行会在时间戳后增加明显状态标记：`[OK]` 成功或稳定、`[FAIL]` 请求/同步/更新失败、`[SKIP]` 暂不自动或跳过、`[RUN]` 启动/开始周期、`[INFO]` 其他过程信息。标记始终保留，即使日志面板不支持颜色也能快速扫描。

每轮同步完成后还会输出 `[TABLE]` 汇总表。账户 worker 的表格按“账号、当前倍率、上游倍率、充值折扣、预期倍率、结果、代理”显示，分组 worker 的表格只显示分组倍率；两张表分别按账号或分组去重，每个对象只显示一行。账户表的“上游倍率”是本轮探测或计算得到的未打折候选值，“预期倍率”是上游倍率乘 `recharge_discounts` 中的充值折扣后的最终账户倍率；没有可用候选时上游倍率和预期倍率显示 `-`，有效账号未配置域名时充值折扣显示 `1.0000`，尚未解析账号域名时显示 `-`。配置为手动维护的账号上游倍率、充值折扣和预期倍率均显示 `-`，结果为 `暂不自动｜手动维护`。账户表中的代理地址会脱敏。分组表不显示代理，因为分组同步不直接使用代理，并包含独立的“说明”列；详细动态计算指标仍只出现在普通运行日志中。使用 `view-sync-logs.bat once` 或对应的 `account-once` 可以查看最近一轮的表格。

账户表的“结果”使用短分段显示状态、来源和必要的原倍率，例如 `检查｜自动探测`、`稳定｜上游同步`、`已更新｜请求计算｜原 0.1500`。`自动探测`表示 Sub2API billing，`上游同步`表示 NewAPI 价格表或计费日志，`请求计算`表示 `/v1/usage` 的实际成本比。系统优先读取 Sub2API 已解析倍率，其次读取上游价格表或最新计费日志；只有直接倍率不可用时才回退到请求计算，因此来源由本轮证据决定，不按渠道名称固定。三种结果都会再乘 `recharge_discounts` 中的充值折扣。`原` 表示本轮写回前的账户倍率。

两张表共用以下状态：

- `检查`：本轮请求和模板检查完成，但暂时没有可写回候选。
- `稳定`：候选倍率与当前值一致，无需写回。
- `预览`：计算出新值，`dry_run` 不写回倍率。动态分组预览不推进正式水位或清除待发布目标，账户模式照常记录余额基线和候选值。
- `已更新`：Admin API 已成功写入。
- `暂不自动`：为避免猜测而跳过，本轮保持原值。
- `失败`：请求、解析、计算或写回失败，保持原值。
- `未处理`：该行尚未进入本轮处理流程。

如需在支持 ANSI 的终端中给标记着色，可设置 `RATE_SYNC_LOG_COLOR=always`；默认 `auto` 只在交互式终端着色，避免把转义字符写入 Docker 日志采集结果。

`view-sync-logs.bat account` 可持续查看账户 worker，`view-sync-logs.bat account-once` 只查看账户 worker 最近 200 行。

安装后还可以在运行目录使用 `manage.bat status`、`manage.bat logs`、`manage.bat restart`、`manage.bat stop` 和 `manage.bat start`。

## 更新 Sub2API

rate-sync 使用独立目录、镜像、容器和状态卷，正常更新 Sub2API 镜像不会覆盖它。Sub2API 或 PostgreSQL 短暂停机时当前周期会失败，恢复后下个周期继续。

如果未来 Sub2API 修改了账号、分组、渠道绑定表结构，rate-sync 的发现查询需要跟随调整；普通版本更新和渠道增删改名不需要改动。
