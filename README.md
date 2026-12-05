# 搬柜离线验收器（accept）

仅使用 Go 标准库实现的离线验收工具，用于在「两批限制阅览材料临时搬柜」
场景下求一条**维持每一步隔离**的最短搬运序列，并在无解时给出可核验的
不可达证据。

## 语义模型

离散时钟 `t=0,1,2,...`，一次「取放」是一次原子移动，在步骤 `t` 执行、
完成后时钟推进到 `t+1`。

| 规则 | 实现位置与含义 |
| --- | --- |
| 盒内材料整体搬动 | 盒是最小移动单位，不拆分（`engine` 以盒为边） |
| 封存盒不能动 | `Sealed` 盒位置固定，尝试移动计入 `sealed-box-locked` |
| 容量按当时阶段计算 | 每阶段可覆盖柜容量，`CheckLayoutAt` 取 `PhaseAt(t)` 的有效值 |
| 禁止混放关系会变化 | 每阶段独立的无序类别对，逐步校验，而非只看最终布局 |
| 暂存柜只在某时段可用 | 步骤结束时暂存柜非空，则该 `t` 必须落在 `[from, until]` |
| 取放成功才消耗回执 | 先做全部校验，落位成功后才扣减；回执在「取 t」「放 t+1」两端都须有效 |
| 分区隔离 | 盒只能在初始柜所属 `zone` 内流动，越界计入 `zone-crossing` |

### 择优次序

1. 搬动次数最少（BFS 首达层即最短）；
2. 并列时暂存柜占用峰值最小；
3. 再并列时按盒号自然序（`b2 < b10`）、目的柜自然序、回执号取字典序最小路径。

同一布局上按「暂存峰值 + 各回执类别剩余数量」区分标签：相同有效窗口
`[from,until]` 的回执视为可互换类别，只计数不记具体 id，因此即使
`permitCount` 很大也不会产生组合爆炸；输出时确定性选取类别内编号最小的
回执。资源完全相同的标签只保留字典序最小的一条路径。

## 不可达的两类区分

- `BAD_LAYOUT`：最终布局本身违反末阶段容量/冲突，或仍占用暂存柜、缺少目标。
  证据附带全部结构化违规明细，**不启动迁移搜索**。
- `NO_MIGRATION`：最终布局合法，但穷尽可达状态空间后没有合法迁移。
  证据包含：
  - 可达状态数、最大深度、有限视界（时变约束静止点 + 资源状态上界）；
  - 可达状态集合的 SHA-256（排序后逐行哈希，可离线复算）；
  - 拒绝原因直方图（容量、冲突、窗口、封存、分区、无回执、视界裁剪）。

## 独立核对

`internal/oracle` 与引擎**不共享搜索代码**：

- 无 Pareto 剪枝的全量 DFS 枚举（独立的合法性判定与视界计算）；
- 对引擎产出的序列逐步重放，独立核对隔离约束、封存锁定与回执取放两端有效性。
  小柜工单（≤8 盒、≤6 柜）在 CLI 中自动交叉核对。

## 增量重查（封存区分量）

`internal/recheck` 按分区把工单拆成互不相干的迁移分量，用 SHA-256 约束
指纹刻画每个分量。新增一条冲突后：

- 仅两个相关类别都在分量内出现时指纹才变化，只重查受影响分量；
- 其余分量直接复用结论；
- 暂存柜跨分区共享、分区结构变化等触碰全局资源的情形退回全量重算并说明原因；
- 报告给出 `重查分量/总分量` 与按盒数计的实际重算占比。

## 用法

```bash
go build ./...

# 人类可读报告（小工单自动跑 oracle 交叉核对）
go run ./cmd/accept -file task/buffer-transfer.json

# 机器可读 JSON
go run ./cmd/accept -file task/buffer-transfer.json -json

# 标准输入
Get-Content job.json -Raw | go run ./cmd/accept -stdin -json

# 增量重查：-recheck 基线，-file 变更后工单
go run ./cmd/accept -file after.json -recheck before.json

# 调整搜索节点上限（触顶返回 SEARCH_CAP，不可作不可达结论）
go run ./cmd/accept -file big.json -cap 5000000
```

## 工单 JSON

同时支持元组写法（兼容 `task/buffer-transfer.json`）与对象写法：

```json
{
  "cabinets": [["a", 2, {"zone": "z1"}], ["stash", 1, {"buffer": true}]],
  "boxes": [["x", "a", "red", {"sealed": false}]],
  "target": [["x", "b"]],
  "phases": [
    {"name": "free", "startAt": 0, "forbidden": []},
    {"name": "seg", "startAt": 2, "forbidden": [["red", "blue"]],
     "capacity": {"a": 1}}
  ],
  "bufferWindow": [1, 3],
  "permits": [{"id": "p0", "from": 0, "until": 5}],
  "permitCount": 6
}
```

- `permits` 优先于 `permitCount`；`until` 为负数或缺省表示长期有效；
- 都不提供表示不限制回执数量；
- 名为 `buffer` 的柜在没有显式标记时隐式视为暂存柜；
- 解析容忍 Windows UTF-8 BOM。

## 测试

```bash
go vet ./...
go test ./... -count=1
```

覆盖：满柜换位、缓冲柜必要性、窄窗口、回执取放之间到期、回执数量不足、
大量同类回执不膨胀与异构窗口选类、阶段冲突/容量变化、封存锁定、两类
不可达、自然序决胜、BOM、两种 JSON 写法、引擎与 oracle 结论一致性、
CLI 端到端、25 封存区增量重查与共享暂存全量退回。
