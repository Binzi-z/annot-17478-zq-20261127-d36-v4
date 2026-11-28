# residual —— 纯合成存储块映射的只读退役复核

本包面向“归档退役”场景：给定一套**纯内存、纯合成**的存储块映射（逻辑区间、
写时复制块引用、短分片、压缩占用证据、索引代际、快照、固定读者与保留策略），
反向找出所有“被标记为应擦除、但在某个模拟副本里仍有可读取映射”的逻辑字节，
并对证据不足的位置保守地报告“未证”，而不是宣称已擦除。

## 只读与无盘符保证

- `residual` 包的直接导入只有 `fmt`、`sort`、`strings`、`encoding/json`，
  **没有任何 `os`/`syscall`/文件路径/盘符 API**。所有“物理块”都是 Go 结构体；
  大窗口块是稀疏的，字节由确定性 FNV 混合公式现算，不占内存、不落盘。
- CLI（`cmd/residual-audit`）默认只写标准输出；仅当显式传入 `-out` 时才写
  调用者指定的工作区文件，全程不枚举、不打开任何卷或盘符。
- 全部依赖均为 Go 标准库（`go list -deps` 可验证），无第三方模块，原生 Windows 可构建。

## 三态判定（保守偏序）

每个逻辑字节对每个“仍可读取的副本来源”独立解析，再按
`READABLE > UNPROVEN > ERASED` 合并：

| 结论 | 含义 |
| --- | --- |
| `READABLE` | 存在完整且通过块/压缩/引用校验的映射，旧字节确实还能被某副本读出 |
| `UNPROVEN` | 证据不足：下层表遗失、块已释放的悬空引用、去重引用计数失效、压缩解压长度覆盖不足、extent 越界。**绝不据此宣称已擦除** |
| `ERASED` | 所有来源在完整证据下都确认该处是逻辑空洞 |

副本来源的纳入规则同时落实**保留时间、读者生命周期与发散分支**：

- 活跃指针始终纳入；
- 保留期内的快照（含不同分支）全部纳入；过保留期且 `Dropped` 的快照排除并计数；
- 仅 `Active` 的固定读者纳入；超时退出的读者排除并计数。

## 关键语义约束的实现位置

| 题面要求 | 实现 |
| --- | --- |
| 部分写精确遮住指定字节，不把整块判不存在 | 区间事件点切分 + 逐 extent 字节级区间运算（`engine.go` `sourcePieces`/`Sweep`） |
| 多个快照共享同一物理块的一段 | 短分片 extent 共享 `PhysicalBlock`，引用计数独立建模（`fixtures.go`） |
| 共享块尾部 | 同一 `pa-shared`/`pb-frag` 块承载两段不同逻辑区间 |
| 去重引用失效 | `RefCount<=0` 且块仍在 => `dedup-ref-invalid` 的 UNPROVEN |
| 压缩块覆盖 | `CompressionInfo.InflatedLength` 必须覆盖 extent 物理末端，否则 UNPROVEN |
| 快照层级不同版本/发散分支 | 多 `IndexGeneration` + `Snapshot.Branch`，报告逐来源给出可见值 |
| 索引落盘但指针未切换 | `FixtureA`：gen-2 无任何活跃来源引用，其释放/失效条目不产生效力 |
| 短分片发布后旧读者固定映射 | `FixtureB`：`reader-legacy` 固定 gen-1，打洞区仍 READABLE |
| 遗失下层表报未证 | `ExtentTable.Present=false` => `missing-lower-table` 的 UNPROVEN |
| 最早残留字节 / 最短反向引用链 | `DirectiveReport.EarliestResidual` / `ShortestChainGlobal`（含 index→table→extent→block 全跳） |
| 最小残留字节区间 | `ResidualRanges`（逐段并集）与 `ResidualSpan`（最小单区间包络） |

## 小图与大图的两条验证路径

- **小图（A、B）**：`naive.go` 建立朴素逐字节参考表，对每个字节、每个来源各
  解析一次，与区间引擎的结论和字节计数做全量交叉验证（测试中必须零不一致）。
- **大图（large）**：禁止逐字节遍历整个逻辑地址空间。扫描只在 extent/表覆盖的
  边界事件点上进行，复杂度只与映射条目数有关。`Counters` 暴露表查询、extent
  扫描、块校验、字节读取四项计数；测试把逻辑空间从 256 GiB 翻倍到 512 GiB/
  1 TiB（只扩大空闲空洞），断言四项计数完全不变。
- **跨块错位扇出**：`ComputeFanout` 统计被改动范围实际展开的底层块集合、
  与全量图的块数差异，以及头尾错位 + 共享块尾部的 `SlackBytes`。

## 运行方式（Windows / PowerShell）

```powershell
go test ./...
go run ./cmd/residual-audit -map A          # 指针未切换场景
go run ./cmd/residual-audit -map B          # 旧读者固定映射场景
go run ./cmd/residual-audit -map large      # 256 GiB 稀疏大图
go run ./cmd/residual-audit -map large -large-scale 4   # 1 TiB，读计数不变
go run ./cmd/residual-audit -map all -format json       # 机器可读报告
go build -o residual-audit.exe ./cmd/residual-audit
```
