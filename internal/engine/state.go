package engine

import (
	"fmt"
	"sort"
	"strings"

	"example.invalid/annot-47759/internal/model"
)

// 拒绝原因常量——构成可核验证据里的直方图键。
const (
	RejectSealed       = "sealed-box-locked" // 封存盒不可动
	RejectZone         = "zone-crossing"     // 跨分区搬动
	RejectNoPermit     = "no-usable-permit"  // 取或放时刻无可用回执
	RejectCapacity     = "capacity"          // 目标柜超容量（按当时阶段）
	RejectConflict     = "conflict"          // 放入后出现禁止混放
	RejectBufferWindow = "buffer-window"     // 暂存柜在窗口外被占用
	RejectHorizon      = "horizon-cut"       // 越过有限视界（所有时变约束已静止后的冗余环）
)

// Violation 是一条布局违规事实，可直接用于不可达证据。
type Violation struct {
	Reason string `json:"reason"`
	Detail string `json:"detail"`
}

// State 是某一时刻的布局：CabOf[i] 为第 i 个盒（model.Boxes 下标）所在柜下标。
type State struct {
	T     int
	CabOf []int
}

// InitialState 构造 t=0 的初始布局，并保证切片独立。
func InitialState(ins *model.Instance) State {
	cabIdx := ins.CabinetIndex()
	st := State{T: 0, CabOf: make([]int, len(ins.Boxes))}
	for i, b := range ins.Boxes {
		st.CabOf[i] = cabIdx[b.StartCab]
	}
	return st
}

// Clone 返回独立副本。
func (s State) Clone() State {
	c := make([]int, len(s.CabOf))
	copy(c, s.CabOf)
	return State{T: s.T, CabOf: c}
}

// ZoneOf 返回盒所属分区（以初始柜分区为准）。
func ZoneOf(ins *model.Instance, boxIdx int) string {
	return ins.Cabinets[ins.CabinetIndex()[ins.Boxes[boxIdx].StartCab]].Zone
}

// CheckLayoutAt 校验时刻 t 的布局，返回全部违规（不止第一条）。
func CheckLayoutAt(ins *model.Instance, t int, cabOf []int) []Violation {
	return checkLayout(ins, ins.PhaseAt(t), t, cabOf)
}

// CheckLayoutPhase 按指定阶段校验（最终布局用末阶段）。
func CheckLayoutPhase(ins *model.Instance, phaseIdx int, cabOf []int) []Violation {
	return checkLayout(ins, phaseIdx, -1, cabOf)
}

func checkLayout(ins *model.Instance, phaseIdx, t int, cabOf []int) []Violation {
	var violations []Violation

	// 按柜聚合盒。
	byCab := make([][]int, len(ins.Cabinets))
	for bi, ci := range cabOf {
		byCab[ci] = append(byCab[ci], bi)
	}

	for ci, members := range byCab {
		cab := ins.Cabinets[ci]

		// 容量：按当时有效阶段的分区约束。
		capNow := ins.CapacityAt(cab.ID, phaseIdx)
		if len(members) > capNow {
			violations = append(violations, Violation{
				Reason: RejectCapacity,
				Detail: fmt.Sprintf("柜 %s 在阶段 %s 容量 %d，实际 %d 盒: %s",
					cab.ID, ins.Phases[phaseIdx].Name, capNow, len(members), joinBoxNames(ins, members)),
			})
		}

		// 冲突：同柜任意两盒的类别对落在禁止关系内即违规。
		for i := 0; i < len(members); i++ {
			for j := i + 1; j < len(members); j++ {
				a, b := ins.Boxes[members[i]], ins.Boxes[members[j]]
				if ins.ConflictAt(a.Cat, b.Cat, phaseIdx) {
					violations = append(violations, Violation{
						Reason: RejectConflict,
						Detail: fmt.Sprintf("柜 %s 内 %s(%s) 与 %s(%s) 在阶段 %s 禁止混放",
							cab.ID, a.ID, a.Cat, b.ID, b.Cat, ins.Phases[phaseIdx].Name),
					})
				}
			}
		}

		// 分区：盒只能留在自身分区的柜中（空分区视为中性）。
		for _, bi := range members {
			origin := ZoneOf(ins, bi)
			if origin != cab.Zone {
				violations = append(violations, Violation{
					Reason: RejectZone,
					Detail: fmt.Sprintf("盒 %s 属于分区 %q，越界到分区 %q 的柜 %s",
						ins.Boxes[bi].ID, origin, cab.Zone, cab.ID),
				})
			}
		}

		// 暂存窗口：状态存在的时刻 t 上暂存柜非空，则 t 必须落在窗口内。
		// t<0 表示最终布局静态校验，单独由目标完整性保证暂存柜清空。
		if cab.Buffer && t >= 0 && len(members) > 0 {
			if t < ins.BufFrom || t > ins.BufUntil {
				violations = append(violations, Violation{
					Reason: RejectBufferWindow,
					Detail: fmt.Sprintf("暂存柜 %s 在时刻 t=%d 被占用，但窗口为 [%d,%d]",
						cab.ID, t, ins.BufFrom, ins.BufUntil),
				})
			}
		}
	}
	return violations
}

// TargetAssignment 构造目标布局；missing 非空表示有非封存盒缺少目标。
func TargetAssignment(ins *model.Instance) (cabOf []int, missing []string) {
	cabIdx := ins.CabinetIndex()
	cabOf = make([]int, len(ins.Boxes))
	tm := ins.TargetMap()
	for i, b := range ins.Boxes {
		if b.Sealed {
			cabOf[i] = cabIdx[b.StartCab] // 封存盒固定
			continue
		}
		want, ok := tm[b.ID]
		if !ok {
			missing = append(missing, b.ID)
			continue
		}
		cabOf[i] = cabIdx[want]
	}
	return cabOf, missing
}

func joinBoxNames(ins *model.Instance, idxs []int) string {
	names := make([]string, len(idxs))
	for i, bi := range idxs {
		names[i] = ins.Boxes[bi].ID
	}
	sort.Slice(names, func(i, j int) bool { return model.NaturalLess(names[i], names[j]) })
	return "[" + strings.Join(names, ",") + "]"
}
