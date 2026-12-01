# REST 接口参考

> **本文写于旧接口客户端时期**(`dexos` 包的 `Client` / `Session`)。那套客户端走 dex-os 的旧公开端点,dex-os 正在退役它们,入口已标 Deprecated。新接入用 `dexosv1`,代码以 [README](../README.md)、`dexosv1` 的文档注释与 `examples/` 为准;本文的概念部分(账号体系、原子换单、读一致性、拒因、做市完整性边界)仍然适用。

网关默认监听 `:8080`。所有价格为 tick、数量为 lot、金额为 quote quantum(字符串)。

> 金额字段一律是**字符串**:内核用 i128,JSON number 装不下,转 float 会在大额上悄悄丢精度。

---

## 只读

### `GET /health`

存活探测。返回纯文本 `ok`。

### `GET /version`

状态机**语义指纹**。接入时值得核一次 —— `codecVer` 对不上意味着规范编码可能已经变了,
而那种错误只表现为「签名一律被拒」。

```json
{"pkg":"0.1.0","snapshot_ver":19,"codec_ver":1,"build_id":"dev"}
```

### `GET /config`

**连接参数发现。** 有了它,接入方只需要知道一个网关地址 —— SDK 的
`dexos.Connect` / `dexos.Discover` 就是读这里。

```json
{
  "chainId": 11155111,
  "domain": {"name":"dex-os","version":"1","verifyingContract":"0x0000…0000"},
  "deposit": {
    "systemGateway": "0x5E34…5d68",
    "tokens": [{"token":0,"erc20":"0xc607…1c86","extraWeiDecimals":0,"finalized":true}]
  },
  "codecVer": 1, "snapshotVer": 19, "finalityMode": "head",
  "fundingTickSec": 3600
}
```

`fundingTickSec` 是资金费结算周期(秒),全市场共用,取自撮合结算实际用的配置。读模型未就绪时为
`null`;SDK 的 `Config.FundingTickSec` 缺失或 `null` 都是 nil(未公布),不当 0。

`token` 映射取自**内核**(`LinkToken` 写进状态机,入金识别按它判定),不是另存的副本。

`deposit.systemGateway` **可能缺失** —— 它是宿主/中继层概念,内核不认识它,
只有部署信息被注入网关时才给得出。缺失意味着「这个节点没告诉你」,
而不是「不需要入金地址」:此时应当向运营方索要,**不要猜**。

### `GET /agent/:addr`

这把 API 钱包被**哪些账户**授权。`dexos.New` 用它把身份补全 —— 所以接入方
**不需要被告知内核账户号**。

```json
{"agent":"0xd864…d001","nextNonce":3,
 "grants":[{"master":4,"validUntilMs":"0","expired":false},
           {"master":9,"validUntilMs":"1789…","expired":false}]}
```

返回的是**列表**:主账户与各个子账户可以分别授权同一把 key(状态机按
`(账户, agent)` 对记账),撤销其中一个不影响其余。只有一条时 `New` 直接用;
多于一条**必须**用 `ForAccount` 指明,否则返回 `ErrAmbiguousAccount`。

**一份授权都没有才 404**(没授权过与已全部撤销在这里是同一件事)。过期的条目
照常返回并标 `expired` —— 「没授权」要去前端授权、「已过期」要去续期,
处置不同,合并成一句会让人往错方向查。

`nextNonce` 是 **agent 地址自己的**计数器,与 master 的 nonce 无关,
也不随某一条授权被撤销而重置(防旧签名重放)。

### `GET /markets`

```json
{"markets":[{
  "market":0,"symbol":"BTC-USD","status":"Active",
  "oracle":118000,"mark":118003,"bestBid":117977,"bestAsk":118023,
  "openInterestLots":200,"fundingRatePpm":0,"fundingIndex":"0",
  "initialMarginPpm":50000,"maintenanceFractionPpm":600000,
  "quotePerTickLot":1000,"priceDecimals":0,"sizeDecimals":3,
  "minNotional":"0"
}]}
```

- `minNotional` 是下单最小名义额,计价币原子单位的十进制整数串(与 `oiCapNotional` 同口径)。
  `"0"` = 场所明确不设名义额下限(执行层下单下限只有 1 手);旧网关缺该字段时 SDK 的
  `Market.MinNotional` 为 nil(未公布),不当 0。非负整数以外的值整个目录读取报错。

- `kind` 是 `"perp"` 或 `"spot"`;现货对另带 `base` / `quote`(内核 token id)与 `basePerLot`。
  现货成交是两腿过账,没有仓位 / 资金费 / 清算;合约专属命令在现货市场上一律 `SpotUnsupported`。
- `mark` 是标记价:`clamp(median3(oracle, median3(bid,ask,last), oracle+basis), oracle±2%)`。
  **盘口对称且无成交时 `mark == oracle`** —— 两个数一样不是 bug。
- 计价与清算判定用 `mark`(Hyperliquid 式,只在喂价节拍刷新、抗单笔操纵);`oracle` 只作资金费与最终结算的锚。

### `GET /book/:market?n=<档数>`

```json
{"bids":[[117977,20],[117953,20]],"asks":[[118023,20]],"market":0,"oracle":118000,"seq":8812}
```

每档是 `[价格, 数量]`。bids 按价降序、asks 按价升序。

- `seq` 是这份档位所在的状态点，与写回执、`/fills` 上界同一条序号轴；SDK 的 `Book.Seq`，不带 seq 的旧实例为 nil。
- 读模型还没有齐全的一代时回 503 `read_model_not_ready`，不给空盘口。

### `GET /account/:account`

```json
{"accountId":7,"exists":true,"collateral":"250000000","balances":[],"nc":"250000000","imr":"0",
 "withdrawable":"250000000","feeTier":2,"takerFeePpm":350,"makerFeePpm":-20}
```

- `takerFeePpm` / `makerFeePpm` 是本账户的档位费率（ppm），与其余字段同一代状态；`makerFeePpm` 负数为返佣。只在该市场没启用市场级协议费率（dex-os D27）时等于实收，启用时以市场费率加附加费为准。
- `feeTier` 为 null 表示按基准费率；账户不存在时两项费率为 null。SDK：`Client.Account`。
- 带 `?market=N` 时另给 `marketFees`：本账户在该市场**实际被收**的费率，与余额同一代状态。

```json
"marketFees":{"market":0,"rateSource":"market","protocolTakerPpm":600,"protocolMakerPpm":-15,"dexFeeScalePpm":500000,
 "deployerPpm":40,"builderPpm":25,"takerTotalPpm":940,"takerTotalWithBuilderPpm":965,"makerTotalPpm":-15}
```

- `rateSource` 为 `market` 表示按该市场的市场级费率，为 `tier` 表示按账户档位。`takerTotalPpm` = 协议 taker + ⌊协议 taker × `dexFeeScalePpm` / 1e6⌋ + `deployerPpm`；有 builder 归属时再加 `builderPpm`。实收是各腿分别截断后相加，所以可能差 1。maker 没有附加费，`makerTotalPpm` = `protocolMakerPpm`。
- 账户不存在时 `marketFees` 为 null；市场不存在回 404 `unknown market`。SDK：`Client.AccountInMarket`。账户存在而费率缺失、缺字段或市场号不符时报错，不补 0。

### `GET /risk/:account`

```json
{"exists":true,"accountId":3,"collateral":"49992707060","nc":"49992707060",
 "imr":"0","mmr":"0","withdrawable":"49992707060","nextNonce":0,
 "positions":[{"market":0,"lots":200,"costBasis":"23625880000","fundingIndex":"0"}]}
```

- `balances` 是统一账户的各 token 余额(token 0 = USDC,`collateral` 就是它的 `amount`);
  `hold` 是现货挂单冻结额,`available = amount − hold`。只有 USDC 作合约抵押,其余 token 不进 `nc` / `imr`。
- `nc − hold(USDC) < mmr` 即可被清算。**这是权威判定**,前端展示的强平价只是估算。
- `nextNonce` 是 **master 账户**的计数器(授权/撤销/提款用),不是 agent 的。
- `collateral` 是现金:买入已付全额名义,所以持仓账户常为负;`nc = collateral + Σ仓位市值 + Σ未结算资金费`。
- `epoch` / `asOfSeq`(dex-os #28 起):这份视图所在的执行纪元与日志位置,与余额、仓位同一次取得;
  `asOfSeq` 与 `/book` 的 `seq` 是同一条轴,`<asOfSeq>-65535-4294967295` 可直接作 `/fills` `/ledger` 的 `upper`。
  SDK:`Risk.Epoch` / `Risk.AsOfSeq`(老网关不给时为空 / nil)。
- `groups[]`:各抵押 token 的风险组(`token`、`nc`、`imr`、`mmr`、`openOrderMargin`、`withdrawable`),
  dex-os #29 起与余额、仓位、`asOfSeq` 同一次取视图。SDK:`Risk.Groups`(老网关不给时为 nil,不补空组)。

### `GET /orders/:account?market=<m>`

```json
{"account":3,"market":0,"seqs":[337,336],
 "orders":[{"seq":337,"side":"buy","price":117867,"lots":1,"remaining":1}]}
```

`seqs` 是便捷数组,直接喂给撤单/换单。

### `GET /agents/:master`

该账户授权过的 API 钱包。

```json
{"master":3,"nowMs":"1788333385329","agents":[
  {"address":"0x…","validUntilMs":"1803887990472","expired":false,"nextNonce":2}]}
```

- **过期条目照常返回**并带 `expired` —— 它们仍占着那个地址(重授同一地址是更新有效期
  而不是新建),看得见才管得着。
- `nextNonce` 是**这个 agent 自己的**计数器,代执行签名要用它。

### `GET /fills`

账户维度的**成交账本**,断线补拉走这条(`/trades` 是行情:市场级最新 200 笔、降序、无游标)。

| 参数 | 含义 | 缺省 |
|---|---|---|
| `account` | 账户号(必填) | — |
| `market` | 只看某个市场 | 全部 |
| `after` | 游标:只返回**严格大于**这个 id 的成交;给了就必须同时给 `epoch` 与 `upper` | 从头 |
| `epoch` | 游标所属纪元,不符即 409 | — |
| `upper` | 本轮上界 `<seq>-<sub>-<idx>`;越过本副本完整前缀即 400 `not yet complete` | 当前完整前缀 |
| `limit` | 本页条数,1..=1000 | 200 |

```json
{"account":7,
 "fills":[{"id":"4821-0-3","seq":4821,"sub":0,"idx":3,
           "market":0,"price":77500,"lots":60,"side":"buy","role":"taker",
           "order":1042,"counterOrder":991,"fee":"1200","ts":1758153600000}],
 "next":"4821-0-3","hasMore":true}
```

- 按成交身份**升序**;`next` 直接当下一页的 `after`。**`hasMore` 为 `false` 才代表拉齐了**,
  本页条数不足 `limit` 不能当结束。
- `id` = `"<seq>-<sub>-<idx>"`(日志下标 / 条目内请求下标 / 批内事件下标),三段都来自确定性重放,
  每个副本同值;与事件流里同一笔的 `Event.ID()` 逐字符相同。`seq` 一段不够用:一条命令扫十个
  maker 就是十笔成交共用一个 `seq`。
- `side` / `role` / `order` / `fee` 按**本账户视角**给;`counterOrder` 是对手方那张单。
- `fee` 是 `*string`:`null` = 服务端不知道(2026-09-19 之前落库的旧成交),`"0"` = 确实没收费。
  口径:taker 费按**整单**收一次再按名义额摊回每一笔,同一张单各笔之和 = 实收(dex-os
  `INV-FEE-ATTRIB`),可以直接用它算盈亏;maker 为负 = 返佣。

Go SDK:`s.Fills(ctx, dexos.FillQuery{After: lastSeenID, Epoch: lastEpoch})` **自动翻页到上界**(续页带回第一页的 `epoch` + `upper`),游标不前进、页间上界漂移即报错;纪元不符 → `ErrHistoryEpochMismatch`,与缺口相交 → `*HistoryUnavailableError`;
`FillQuery.Limit` 只在「看一眼」时用,补拉用它等于给自己留一个看起来成功的漏拉。
从游标续拉而不给 `FillQuery.Upper` 时,SDK 先发一页**不带游标**的探测取上界;账户开户被裁出保留窗口后那一页永远 503。
能拿到实时位置(`Risk.AsOfSeq` 或 `/book` 的 `seq`)就给 `Upper: "<seq>-65535-4294967295"`,不发探测;
视图领先于持久历史时得到 `ErrHistoryUpperIncomplete`,稍后用同一上界重读。`/ledger` 同一套,另有 `external=true`
只要入金、出金、转账、金库等外部资金往来(`LedgerQuery.External`,与 `kind` 互斥)。

### `GET /vaults/:id` · `GET /vaults`

单个金库详情 / 全部金库(`{"vaults":[…]}`,每行与详情同形)。SDK 的 `Client.Vault` / `Client.Vaults`
只取以金库身份交易和做准入要用的字段:

```json
{"vault":6,"name":"…","mainAccount":29,"manager":"0x…","hasManager":true,"tradingHalt":false,
 "whitelist":null,"blacklist":[],"maxLeverages":[{"market":0,"symbol":"BTC-USD","maxLeverage":5}],
 "depositorWhitelist":["0x…"],"config":{"managerLiqPortionPpm":null, …}, …}
```

- `mainAccount` 是金库主账户:以金库身份交易时,下单、换单、撤单签的就是它。它没有 owner,
  代它签名、被 agent 代执行时都解析成 manager 账户。
- `manager` 是 manager 账户 owner 的**地址**,不是账户号;待认领(fresh)金库为 `null`,`hasManager` 为 `false`。
- `tradingHalt` 为 `true` 时金库熔断:dex-os 已撤光挂单并强平,新单被拒。
- `whitelist` 为 `null` 是不限市场;是数组时只许其中的市场,删空后的 `[]` 是哪个市场都不许
  (SDK:`HasWhitelist` + `Whitelist`)。`blacklist` 是禁止的市场,`maxLeverages` 是各市场杠杆上限(倍数)。
- `depositorWhitelist` 为空表是不限出资人。`config.managerLiqPortionPpm` 是熔断线,`null` = 永不熔断,建库后不可改。
- 以上字段缺失或自相矛盾时 SDK 一律报错,不补默认值;列表里一行不合格整次报错。
- 不存在回 404 `unknown vault`(SDK:`ErrVaultNotFound`)。这两个接口每次调用都在分析库里扫事件,
  只在开会话、导入、准入这类低频场合读,不要轮询。

### 其他

`GET /account/:id` · `/account/by-address/:addr` · `/account/by-owner/:addr` ·
`/candles?market=&tf=&limit=` · `/trades?account=&limit=` · `/state-root` · `/proof/:id` ·
`/liquidity-tiers` · `/vaults`

---

### 范围说明

本 SDK 只包 **API 钱包能做的事**(交易)与做这件事需要的只读面。网关另有一批**主钥匙**写端点
(`POST /order` `/cancel-order` `/conditional` `/twap` `/tpsl` `/withdraw` `/transfer` `/subaccount`
`/vault*`)与行情 / 账本读面(`GET /trades` `/candles` `/withdrawals/mine` `/state-root` `/proof/:id`
`/liquidity-tiers` `/account/:id`),不在 SDK 里 —— 提款、转账、金库是主账号在前端 / 自己的签名代码里
做的事,放进跑策略的机器等于把主钥匙放上去。完整端点清单看节点自带的交互式文档 `GET /docs`。

建库、认领、存取和改金库配置仍不进 SDK;**以 API 钱包代金库交易**是交易,在范围内:
`dexos.New(ctx, url, apiKey, dexos.ForVault(id))` 开出的会话账户是金库主账户,这把 key 的授权批在
manager 账户上(dex-os 按 (agent, manager 账户) 查授权,agent nonce 照旧按 agent 地址计)。
对金库主账户批授权会被接受,但永远用不上。manager 名下的 agent 能交易他管理的**所有**金库,dex-os 无法按金库限定。

## 主账号签名(管理 API 钱包)

EIP-712 域固定为:

```json
{"name":"dex-os","version":"1","chainId":<节点 chainId>,"verifyingContract":"0x0…0"}
```

`verifyingContract` 恒为零地址 —— 验签在 STF 内完成,没有链上验证合约。

### `POST /agent/approve`

```
ApproveAgent(address owner,uint32 master,address agent,uint64 validUntilMs,uint64 nonce)
```

```json
{"owner":"0x…","master":3,"agent":"0x…","validUntilMs":1803887990472,
 "nonce":0,"signature":"0x…"}
```

`validUntilMs` 为 `0` 表示永不过期。nonce 用 **master 账户**的。

同一把 agent 可被**多个账户各自授权**;对同一 (账户, agent) 对重复授权 = 顺延有效期。

注意 agent 的 nonce 按**地址**计、不按账户计:同一把 key 授权给多个账户时,
这几个账户共用一条 nonce 序列,并行发单会互相踩(报 `NonceMismatch`,与授权无关)。
拒因:`AgentExpired`(给的有效期已是过去)。

### `POST /agent/revoke`

```
RevokeAgent(address owner,uint32 master,address agent,uint64 nonce)
```

幂等。撤的是 **(agent, master) 这一条**,不是标记过期 —— 撤完该 agent 替**这个账户**签的任何
东西立刻返回 `UnknownAgent`;它若还被别的账户授权着,那些仍然有效,要各撤一次。

---

## API 钱包签名(交易)

三个写入口共用同一套机制:

```
规范编码内层命令 → keccak256 → AgentExec(bytes32 commandHash,uint64 nonce) → agent 签名
```

服务端按请求体里的 JSON **重建**内层命令,再用自己的编码器重编、比对哈希。
所以 JSON 字段与你签名时编码的命令必须描述同一条命令,否则 401。

nonce 用 **agent 自己的**(`/agents/:master` 里的 `nextNonce`)。

### `POST /batch` — 批量下单

内层命令 `BatchPlace`。逐张独立判定,一张失败不拖累其余。

```json
{"agent":"0x…","account":3,"nowMs":1788333385329,"nonce":0,"signature":"0x…",
 "orders":[{"market":0,"side":"buy","price":117900,"lots":1,"tif":2,"reduceOnly":false}]}
```

`tif`:`0` GTC · `1` IOC · `2` PostOnly · `3` FOK。

`nowMs` 由**客户端**提供并进入签名 —— 内核不读时钟,一切非确定输入由命令携带。

### `POST /cancel` — 批量撤单

内层命令 `BatchCancel`。逐张尽力而为(不存在/已成交/非本人的跳过)。

```json
{"agent":"0x…","account":3,"market":0,"orders":[337,336],"nonce":1,"signature":"0x…"}
```

注意这条**没有 `nowMs`** —— 撤单不需要时间语义,编码里也没有这个字段。

### `POST /replace` — 原子换单(先撤后挂)

内层命令 `BatchReplace`。

```json
{"agent":"0x…","account":3,"market":0,"cancels":[337,336],
 "orders":[{"market":0,"side":"buy","price":117850,"lots":2,"tif":2,"reduceOnly":false}],
 "nowMs":1788333385329,"nonce":2,"signature":"0x…"}
```

事件序列必然是先 `OrderCanceled` 后 `OrderAccepted` —— 顺序即语义。反过来会让新旧报价
短暂同时在簿上,名义敞口瞬时翻倍,可能撞上保证金检查让新单被拒。

SDK 的 `Session.ReplaceWithReceipt` / `Client.BatchReplaceWithReceipt` 仍调用此接口，
额外保留本地签名请求身份及已解析响应（seq、可选 sub/folded、聚合计数/状态、拒因和事件）。
`folded=false` 不视为执行成功；逐项结果 `items` 是结局依据，聚合计数与事件只作交叉核对。缺失的可选字段保留 nil。
一个请求不等于全成功或全回滚；详情与恢复限制见 [做市接入完整性边界](LIQUIDITY-INTEGRATION.md)。

---

## 读一致性:read-your-writes

生产部署把读打到**只读副本**(Raft learner)上,副本天然落后于 leader。
不处理的话,一次成功的写紧跟一次查询,可能读到**旧状态且没有任何报错** ——
「下单成功」后面跟着「暂无委托」。

协议只有两个头:

| 头 | 方向 | 含义 |
|---|---|---|
| `x-dexos-seq` | 响应 | 写:这次写的**提交位号**(Raft log index);读:副本的**已应用位号** |
| `x-dexos-min-seq` | 请求 | 「我至少要看到这条日志之后的状态」 |

副本收到 `x-dexos-min-seq: N` 时:已应用 ≥ N 就作答;落后就最多等
`READ_WAIT_MS`(默认 500ms);仍落后则返回 **412**,体里给出 `applied` 与 `required`:

```json
{"error":"replica behind","applied":8213,"required":8460}
```

**412 是好消息**:它意味着副本宁可明说落后,也不返回旧值。api 层收到 412 会先
换一台副本重试,整池都落后才回落到 core。

Go SDK **自动维护这条链** —— `Client` 记住见过的最大位号,每个请求自动带上,
成功响应自动推进(`Client.Seq()` / `Client.ObserveSeq()` 可以跨进程手工传递)。
`dexosv1` 里没有专门方法、要额外请求头的账户读用 `Client.AccountGet`:同样带这条链,并返回这次读保证覆盖到的位号。
单成员部署上这两个头没有任何作用,零代价。

## 集群管理(admin)

`x-admin-token` 鉴权,只在内网监听上暴露。

| 端点 | 作用 |
|---|---|
| `GET /internal/cluster/status` | **本节点看到的**拓扑:leader / voters / learners / term / applied |
| `POST /internal/cluster/add-learner` | `{"nodeId":4}` 加只读副本。必须打 leader;幂等 |
| `POST /internal/cluster/membership` | `{"voters":[1,2,3]}` 设 voter **全集**(不是增量 —— 增量在重试下不幂等) |

`status` 是"本节点看到的"而不是"集群的":follower 的视角可能落后。
排障时分别问每一台,不一致的那台就是问题所在。

## 拒因

写操作失败时返回 `{"error":"<拒因>"}`,HTTP 状态:

| 状态 | 含义 |
|---|---|
| 400 | 请求体格式问题(地址不合法、签名不是 65 字节、tif 越界) |
| 401 | 签名验证失败 —— **通常是规范编码或域分隔符不对**,不是密钥问题 |
| 409 | nonce 不匹配(陈旧或跳号) |
| 200 + `status:"rejected"` | **业务拒绝**,`reason` 是内核 `KernelError` 变体名;SDK 抛 `*RejectedError`(终局结论,不重试,不锁会话)。批量写整批被拒但带齐逐项结果时抛 `*BatchOutcomeError`(`Whole` 即这个 `*RejectedError`,`errors.As` 两种都能取到) |

常见业务拒因:

| 拒因 | 含义 |
|---|---|
| `UnknownAgent` | agent 未授权或已被撤销 |
| `AgentExpired` | 授权已过有效期 |
| `AgentScopeViolation` | 该命令不在 agent 白名单内(如提款) |
| `InsufficientMargin` | 前置保证金检查未过 |
| `PostOnlyWouldCross` | PostOnly 会立即穿越 |
| `FokInsufficientLiquidity` | FOK 流动性不足 |
| `ReduceOnlyNoPosition` / `ReduceOnlyWrongSide` | 只减仓:无持仓 / 同向加仓 |
| `OrderNotAligned` | 价格未对齐 tick 或数量未对齐 lot |
| `EquityTierLimitExceeded` | 账户净值档位允许的挂单数用满 |
| `InsufficientBalance` / `NegativeEquity` | 非 USDC 出账超余额 / 账户 USDC 权益为负时任何出账 |
| `SpotUnsupported` | 现货市场上用了合约专属命令 |
| `InvalidConditional` / `InvalidScheduleCancel` | 条件单触发方向或粒度非法 / 断线保护时刻非法 |
| `NonceMismatch` | nonce 陈旧或跳号。发生在 nonce 写入**之前**,计数器没动;`Session` 视为计数器不可信而锁定 |
| `MarketNotTrading` | 市场状态门控(Paused/CancelOnly/FinalSettlement) |

---

## 接入检查清单

1. `GET /config` 取连接参数并核 `codecVer` —— 对不上先停,别去调签名
   (`GET /version` 也给同样的指纹,但不含链与合约信息)
2. `chainId` 与节点一致,否则域分隔符不同,签名一律被拒
3. 分清两个 nonce:master 的用于授权/撤销,agent 的用于交易
4. 撤销后重新授权,agent nonce **不重置**,必须重读
5. 金额字段按字符串解析,别用 float
