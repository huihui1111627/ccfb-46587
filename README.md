# LogSim — 主机日志服务仿真与配置检查工具

用 Go 写的主机日志链路**全仿真 + 配置审计 + 可视化**工具。针对一次真实故障复盘里暴露的问题：

- 日志服务按「每服务 × 时间窗」限速，超量直接丢，只留一句 `Suppressed N messages`；
- 日志占磁盘有上限，到上限按**整个段文件删最老的**；
- 有的机器日志放在内存 tmpfs，重启即没；
- 转发给采集程序的那一路有自己的限速和队列，会积压/溢出；
- 故障时错误日志暴涨，限速和磁盘轮转叠加，最关键的头几分钟可能正好丢失；
- 只看「磁盘剩余空间」的巡检会漏掉上述几乎所有风险。

LogSim 自己造数据（40 台机器、425 个服务、36h 曲线、24h 处舰队级故障风暴、含重启机器），
用**逐条事件仿真**跑完整条链路，并把「窗口推演」的闭式计数与逐条仿真逐窗口对账；
然后批量检查配置、与朴素磁盘检查对比、给出按服务的整改建议，并用**同一条故障曲线重放**验证效果。

## 快速开始

```bash
go test ./...                 # 对账 / 轮转 / 重启 / 建议 / Web API 测试
go run ./cmd/logsim verify    # 全舰队：逐条仿真 vs 窗口推演 逐窗口对账
go run ./cmd/logsim demo      # 跑完整流水线，写出 out/fleet.json、out/report.json、out/report.md
go run ./cmd/logsim serve     # Web 看板，默认 http://localhost:8090
go run ./cmd/logsim serve -addr :8099
go run ./cmd/logsim check     # 命令行打印全部配置问题
go run ./cmd/logsim gen -out out
```

Web 页面四个视图：

1. **舰队总览**：总量/丢弃/保留 KPI、两种检查口径对比、朴素检查漏报的高风险机器 Top、
   可搜索/筛选/排序的 40 机清单。
2. **机器详情**（`#/m/m-01`）：每服务分钟级速率/丢弃曲线（可切换指标、点选服务、
   悬停读数、故障头红色阴影）、Top 丢弃窗口表、段文件时间轴（蓝=保留、红斜纹=整文件轮转删除、
   紫斜纹=重启清空、竖线=故障/重启）、保留字节覆盖图、转发队列/吞吐图、重启记录、
   带证据的问题清单、**交互推演沙箱**（改限速/后端/容量/转发后实时重跑）、
   一键生成推荐方案并展示前后对比与改后曲线。
3. **配置检查**（`#/checks`）：按规则统计、严重度/规则/关键词筛选，每条问题带仿真证据和修复建议；
   下方是与「只看磁盘剩余」检查的逐机对照。
4. **修改前后对比**（`#/compare`，可带机器 `#/compare/m-07`）：全舰队整改前后 KPI、
   逐机 diff 表、单机变更清单（before/after）、重放后残留问题（工具不把建议包装成万能解）、改后曲线。

前端是原生 HTML/CSS/JS + 手写 SVG 图表，**无外部依赖、无需构建前端**，通过 `go:embed` 打进二进制。

## 仿真模型与真实默认值

| 环节 | 模型 | 对齐的真实默认/可配项 |
|---|---|---|
| 日志产生 | 每服务一条分段速率曲线，10s 单元格整数事件数 + 确定性抖动；三类原型：安静（0.03–0.5 条/s）、一直吵（8–60 条/s）、故障刷屏（关键服务峰值 1.4k–6.8k 条/s，持续 15–40min，错误行 220–600B） | 业务服务日志曲线；故障时堆栈日志变大 |
| 摄入限速 | 每服务固定时间窗 `IntervalSec/Burst`：窗内最多收 Burst 条，超出丢弃；每窗有丢弃时注入一条 `Suppressed N messages ...` 汇总行（该汇总行自身不再被限速） | journald 风格 `RateLimitIntervalSec=30` / `RateLimitBurst=10000`；可按服务 override；造数里含 10s/120、60s/300、10s/80 等过紧配置 |
| 存储 | 多 store（default + 关键服务独立 store）；段文件按 `SegmentMaxBytes` 滚动；总量超 `MaxUseBytes` 时从最老的**已密封整段**开始删，直到低于上限；记录每段起止时间/字节/事件数/分钟直方图/关键头计数 | `SystemMaxUse`、`SystemMaxFileSize`、按最老文件 vacuum；删除单位是整个文件 |
| 内存后端 | `backend=memory`（tmpfs）同样有上限与整段轮转；机器重启时刻清空全部内存段并记录 | `/run/log/journal` 是 tmpfs，重启丢失 |
| 重启 | 机器可带多个重启时刻；重启关闭当前限速窗并补发汇总、清空内存 store、重置转发队列（丢失计数）；磁盘 store 不受影响 | 主机重启 |
| 转发 | 独立限速：令牌桶（速率 `RatePerSec` + 桶容量 `BurstEvents`，按 10s 单元连续记账）、有界 FIFO 队列 `QueueMaxEvents`，队列满丢弃入站；输出队列峰值（排空后真实积压）、最老日志延迟、分钟队列/吞吐序列、重启丢队列 | 采集 agent/relay 自己的限速与 buffer；造数里含 120–210 条/s、队列 1–2 万的慢转发机器 |

所有随机数来自固定种子（`scenario.FleetSeed=20261204`），同一配置重复仿真结果逐字节一致；
推荐重放与交互推演复用同一条曲线，保证 before/after 可比。

## 对账：推演与逐条仿真必须对上

- 曲线的最小分辨率是 10s 单元格；所有限速窗间隔（10/30/60s）都是 10s 的整数倍且与时间轴原点对齐，
  因此一个限速窗恰好是若干完整单元格。
- **逐条引擎**（`internal/sim/sim.go`）：每个日志事件独立走限速状态机 → 段追加 → 容量 enforcement → 转发单元。
- **窗口推演**（`internal/sim/deduce.go`）：`accepted=min(offered,burst)`、`dropped=max(0,offered-burst)`
  的闭式公式，按窗口对单元格求和。
- 每次 `RunMachine` 都逐窗口比较两条路径的 Offered/Accepted/Dropped，结果写入 `MachineResult.ReconcileOK`；
  `go test ./...` 与 `logsim verify` 在全舰队约 20 万个窗口上断言零不一致。
- 保留时间范围也来自逐条仿真维护的段清单（存活段 = 删除后剩余的时间后缀），不是按容量估算。

## 配置检查与朴素对照

`internal/analyze/check.go` 的规则（每条问题带 `evidence` 和 `fixHint`）：

- `rate_tight`：限速丢弃（区分「配置本身过紧」与「默认档也挡不住故障峰值」；关键服务头几分钟任何丢弃都是 critical）；
- `memory_storage`：日志在内存 + 重启/轮转证据；
- `retention_short`：任一 store 仿真回看 < 24h（<6h 为 critical）；
- `forward_backlog`：队列溢出丢弃 / 延迟 >60s / 积压过大；
- `critical_not_isolated`：关键服务没有独立磁盘 store；
- `cap_over_volume`：日志上限超过卷可用空间（或活动段超 MaxUse）。

朴素对照 `NaiveDiskCheck` 只看文件系统剩余（<10% 或 <1GiB 才告警）——它能发现 3 台刻意构造的近满卷主机，
却对限速丢弃、内存重启、回看不足、转发积压完全无感。本次合成舰队的结果：

| 口径 | 标记机器 |
|---|---:|
| 朴素磁盘剩余检查 | 3 |
| 本工具（有 critical/high 问题） | 40 |
| 朴素检查漏报（我方高风险但磁盘充足） | **37** |

## 配置建议与改后重放

`internal/analyze/recommend.go` 对每台机器生成目标配置，并用同一 `MachineScenario` 重放：

1. **按服务分别限速**：统一 30s 窗，`burst = ceil(该服务最大窗口来量 × 1.3) + 100`（下限 200）；
2. **关键服务单独存**：新建 `critical` 磁盘 store，仅绑定 critical 服务，容量按其写入量 ×2.25；
3. **普通存储扩容**：磁盘 `/var/log/logd`，MaxUse 按普通服务写入量 ×2.25（等效 ≥72h 保留），段大小按容量 1/16 钳制；
4. **内存转磁盘**；
5. **转发提速**：`RatePerSec ≥ 峰值 10s 入队速率/10 × 1.2`（下限 5000），突发 2×rate，队列 ≥30s 产量；
6. 卷空间不足时按可用 90% 压缩并**额外给出 `disk-expand` 扩容/清理动作**——重放会如实保留残留风险
   （本次 3 台 20GiB 卷已用 18.5GiB 的机器改后仍只有 ~11.8h 回看、关键头仍可能被删，问题数 6）。

本次全舰队前后对比（确定性数据）：

| 指标 | 改前 | 改后 |
|---|---:|---:|
| 日志来量 | 548.3M（曲线不变） | 548.3M |
| 限速丢弃 | 209.6M（38.2%） | **0** |
| 故障头 5min 关键日志被限速丢弃 | 19.2M | **0** |
| 故障头关键日志仍在磁盘 | 1.6M | **20.1M**（受 3 台满卷机器约束，理论头来量 21.6M） |
| 转发队列丢弃 | 2.0M | **0** |
| 配置问题（严重） | 159（62） | **6（0）**（仅剩 3 台满卷机的回看告警，需扩容） |

## 代码结构

```
cmd/logsim/            CLI：demo / check / verify / gen / serve，Markdown/JSON 报告
internal/model/         配置与场景类型、时间轴常量、默认值
internal/scenario/      确定性舰队生成（40 机/425 服务/7 种画像/重启）+ 速率曲线单元格
internal/sim/           逐条事件仿真引擎、窗口推演与对账、结果类型
internal/analyze/       规则检查、朴素磁盘对照、建议生成、前后对比重放
internal/web/           HTTP API + go:embed 的前端（index.html / app.js / styles.css）
internal/web/assets/    原生 SPA（SVG 图表引擎、四个视图、交互沙箱）
out/                    `demo` 生成的 fleet.json / report.json / report.md（样例产物）
```

## API（serve）

- `GET /api/meta` — 时间轴/种子/规模
- `GET /api/fleet` — 舰队逐机摘要 + 汇总/规则计数/朴素对照统计
- `GET /api/checks` — 全部机器的完整问题清单
- `GET /api/machines/{id}` — 单机完整仿真结果 + 检查结果
- `POST /api/simulate` — `{machineId, config}` 用自定义配置重放同一服务曲线（交互沙箱）
- `GET /api/recommend/{id}` — 推荐配置 + 变更清单 + before/after 完整结果与 diff
- `GET /api/compare/fleet` — 全舰队推荐重放的逐机 diff 与汇总
