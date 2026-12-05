// Package oracle 用与 engine 完全独立的实现做交叉核对。
//
// 它不复用 engine 的 BFS/Pareto 代码，而是对小柜工单做无剪枝的全量
// 深度优先枚举（仅按“布局+时刻+剩余回执”去重），并独立重放引擎给出
// 的搬运序列，逐步核对隔离约束与回执消耗，防止单一实现的系统性偏差。
package oracle

import (
	"fmt"
	"sort"

	"example.invalid/annot-47759/internal/model"
)

// Result 是全枚举结论。
type Result struct {
	Reachable       bool
	InitialLegal    bool // 初始布局是否独立校验通过
	MinMoves        int  // 不可达时为 -1
	ReachableStates int
	Truncated       bool
	// MinPeakByDepth 记录每个可达深度上观察到的最小暂存峰值。
	MinPeakByDepth map[int]int
}

type oNode struct {
	t       int
	cabOf   []int
	permRem map[string]bool // nil 表示不限量
	peak    int
}

// Enumerate 对工单做无 Pareto 剪枝的全枚举。nodeCap 触顶时 Truncated=true。
func Enumerate(ins *model.Instance, nodeCap int) Result {
	if nodeCap <= 0 {
		nodeCap = 500_000
	}
	goal, missing := engineTarget(ins)
	res := Result{InitialLegal: true, MinMoves: -1, MinPeakByDepth: map[int]int{}}
	if len(missing) > 0 {
		return res
	}

	start := oNode{
		t:       0,
		cabOf:   make([]int, len(ins.Boxes)),
		permRem: map[string]bool{},
	}
	cabIdx := ins.CabinetIndex()
	for i, b := range ins.Boxes {
		start.cabOf[i] = cabIdx[b.StartCab]
	}
	if len(ins.Permits) > 0 {
		for _, p := range ins.Permits {
			start.permRem[p.ID] = true
		}
	} else {
		start.permRem = nil
	}
	start.peak = bufCount(ins, start.cabOf)
	// 与 engine 对齐：初始布局非法时不存在任何迁移，直接判不可达。
	if !independentLegal(ins, 0, start.cabOf) {
		return Result{MinMoves: -1, InitialLegal: false, MinPeakByDepth: map[int]int{}}
	}
	horizon := independentSettle(ins) + independentResourceCount(ins)

	visited := map[string]bool{nodeKey(ins, start): true}
	stack := []oNode{start}
	nodes := 0
	bufIdx := -1
	if ins.HasBuffer() {
		bufIdx = cabIdx[ins.BufferID]
	}

	for len(stack) > 0 {
		n := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		nodes++
		res.ReachableStates++
		if nodes >= nodeCap {
			res.Truncated = true
			return res
		}

		same := len(n.cabOf) == len(goal)
		if same {
			for i := range goal {
				if n.cabOf[i] != goal[i] {
					same = false
					break
				}
			}
		}
		if same {
			if res.MinMoves < 0 || n.t < res.MinMoves {
				res.MinMoves = n.t
			}
			if cur, ok := res.MinPeakByDepth[n.t]; !ok || n.peak < cur {
				res.MinPeakByDepth[n.t] = n.peak
			}
			res.Reachable = true
			continue
		}

		// 独立枚举所有“盒 × 目的柜”，顺序固定以保证可复验。
		if n.t >= horizon {
			continue
		}
		for _, bid := range ins.SortedBoxIDs() {
			bi := ins.BoxIndex()[bid]
			if ins.Boxes[bi].Sealed {
				continue
			}
			from := n.cabOf[bi]
			zone := ins.Cabinets[cabIdx[ins.Boxes[bi].StartCab]].Zone
			for toCi, cab := range ins.Cabinets {
				if toCi == from || cab.Zone != zone {
					continue
				}
				// 独立的回执判定：取、放两端均有效且仍持有，成功才消耗。
				pid, ok := pickPermit(ins, n.permRem, n.t, n.t+1)
				if len(ins.Permits) > 0 && !ok {
					continue
				}
				next := oNode{t: n.t + 1, cabOf: append([]int(nil), n.cabOf...)}
				next.cabOf[bi] = toCi
				if n.permRem != nil {
					next.permRem = map[string]bool{}
					for k := range n.permRem {
						next.permRem[k] = true
					}
					delete(next.permRem, pid)
				}
				occ := 0
				if bufIdx >= 0 {
					for _, ci := range next.cabOf {
						if ci == bufIdx {
							occ++
						}
					}
				}
				if occ > n.peak {
					next.peak = occ
				} else {
					next.peak = n.peak
				}
				if !independentLegal(ins, next.t, next.cabOf) {
					continue
				}
				k := nodeKey(ins, next)
				if visited[k] {
					continue
				}
				visited[k] = true
				stack = append(stack, next)
			}
		}
	}
	return res
}

// pickPermit 独立挑选一条两端有效的回执（自然序最小，保证确定性）。
func pickPermit(ins *model.Instance, rem map[string]bool, tPick, tPlace int) (string, bool) {
	var ids []string
	for _, p := range ins.Permits {
		if rem[p.ID] && p.UsableAt(tPick) && p.UsableAt(tPlace) {
			ids = append(ids, p.ID)
		}
	}
	if len(ids) == 0 {
		return "", false
	}
	sort.Slice(ids, func(i, j int) bool { return model.NaturalLess(ids[i], ids[j]) })
	return ids[0], true
}

// independentLegal 不依赖 engine，独立按时刻重算容量、冲突、分区与暂存窗口。
func independentLegal(ins *model.Instance, t int, cabOf []int) bool {
	phase := 0
	for i, p := range ins.Phases {
		if p.StartAt <= t {
			phase = i
		}
	}
	byCab := make([][]int, len(ins.Cabinets))
	for bi, ci := range cabOf {
		byCab[ci] = append(byCab[ci], bi)
	}
	cabIdx := ins.CabinetIndex()
	for ci, members := range byCab {
		cab := ins.Cabinets[ci]
		cap := cab.Cap
		if ins.Phases[phase].CapOverride != nil {
			if v, ok := ins.Phases[phase].CapOverride[cab.ID]; ok {
				cap = v
			}
		}
		if len(members) > cap {
			return false
		}
		for i := 0; i < len(members); i++ {
			for j := i + 1; j < len(members); j++ {
				a, b := ins.Boxes[members[i]].Cat, ins.Boxes[members[j]].Cat
				if a != b && ins.ConflictAt(a, b, phase) {
					return false
				}
			}
			box := ins.Boxes[members[i]]
			origin := ins.Cabinets[cabIdx[box.StartCab]].Zone
			if origin != cab.Zone {
				return false
			}
		}
		if cab.Buffer && len(members) > 0 && (t < ins.BufFrom || t > ins.BufUntil) {
			return false
		}
	}
	return true
}

// ReplayError 是重放失败点。
type ReplayError struct {
	Step   int
	Reason string
	Detail string
}

// Replay 独立重放一条搬运序列，验证每一步隔离、封存约束与回执消耗。
func Replay(ins *model.Instance, moves []struct {
	BoxID   string
	FromCab string
	ToCab   string
	Permit  string
}) *ReplayError {
	cabIdx := ins.CabinetIndex()
	cur := make([]int, len(ins.Boxes))
	for i, b := range ins.Boxes {
		cur[i] = cabIdx[b.StartCab]
	}
	rem := map[string]bool{}
	for _, p := range ins.Permits {
		rem[p.ID] = true
	}
	if !independentLegal(ins, 0, cur) {
		return &ReplayError{Step: 0, Reason: "initial", Detail: "初始布局不合法"}
	}
	boxIdx := ins.BoxIndex()
	for step, m := range moves {
		t := step + 1
		bi, ok := boxIdx[m.BoxID]
		if !ok {
			return &ReplayError{Step: t, Reason: "unknown-box", Detail: m.BoxID}
		}
		if ins.Boxes[bi].Sealed {
			return &ReplayError{Step: t, Reason: "sealed-box-locked", Detail: m.BoxID}
		}
		if cur[bi] != cabIdx[m.FromCab] {
			return &ReplayError{Step: t, Reason: "stale-from", Detail: fmt.Sprintf("盒 %s 不在 %s", m.BoxID, m.FromCab)}
		}
		if len(ins.Permits) > 0 {
			if m.Permit == "" {
				return &ReplayError{Step: t, Reason: "missing-permit", Detail: m.BoxID}
			}
			if !rem[m.Permit] {
				return &ReplayError{Step: t, Reason: "permit-already-spent", Detail: m.Permit}
			}
			var alive bool
			for _, p := range ins.Permits {
				if p.ID == m.Permit {
					alive = p.UsableAt(t-1) && p.UsableAt(t)
				}
			}
			if !alive {
				return &ReplayError{Step: t, Reason: "permit-expired-between-pick-and-place", Detail: m.Permit}
			}
			delete(rem, m.Permit)
		}
		cur[bi] = cabIdx[m.ToCab]
		if !independentLegal(ins, t, cur) {
			return &ReplayError{Step: t, Reason: "illegal-state", Detail: "搬动后布局违反当时阶段约束"}
		}
	}
	goal, missing := engineTarget(ins)
	if len(missing) > 0 {
		return &ReplayError{Step: len(moves), Reason: "missing-target", Detail: fmt.Sprint(missing)}
	}
	for i := range goal {
		if cur[i] != goal[i] {
			return &ReplayError{Step: len(moves), Reason: "not-at-goal", Detail: ins.Boxes[i].ID}
		}
	}
	return nil
}

func engineTarget(ins *model.Instance) ([]int, []string) {
	cabIdx := ins.CabinetIndex()
	out := make([]int, len(ins.Boxes))
	var missing []string
	tm := ins.TargetMap()
	for i, b := range ins.Boxes {
		if b.Sealed {
			out[i] = cabIdx[b.StartCab]
			continue
		}
		want, ok := tm[b.ID]
		if !ok {
			missing = append(missing, b.ID)
			continue
		}
		out[i] = cabIdx[want]
	}
	return out, missing
}

func bufCount(ins *model.Instance, cabOf []int) int {
	if !ins.HasBuffer() {
		return 0
	}
	bi := ins.CabinetIndex()[ins.BufferID]
	n := 0
	for _, ci := range cabOf {
		if ci == bi {
			n++
		}
	}
	return n
}

func nodeKey(ins *model.Instance, n oNode) string {
	s := fmt.Sprintf("t=%d;", n.t)
	for _, bid := range ins.SortedBoxIDs() {
		bi := ins.BoxIndex()[bid]
		s += bid + "=" + ins.Cabinets[n.cabOf[bi]].ID + ","
	}
	if n.permRem != nil {
		ids := make([]string, 0, len(n.permRem))
		for id := range n.permRem {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		s += "perm=" + fmt.Sprint(ids)
	}
	return s
}

// independentSettle 独立计算时变约束静止时刻（不调用 engine）。
func independentSettle(ins *model.Instance) int {
	s := 0
	if len(ins.Phases) > 0 && ins.Phases[len(ins.Phases)-1].StartAt > s {
		s = ins.Phases[len(ins.Phases)-1].StartAt
	}
	if ins.HasBuffer() && ins.BufUntil > s {
		s = ins.BufUntil
	}
	for _, p := range ins.Permits {
		if p.Until > s {
			s = p.Until
		}
		if p.From > s {
			s = p.From
		}
	}
	return s
}

// independentResourceCount 独立计算静止期资源状态上界。
func independentResourceCount(ins *model.Instance) int {
	layouts := 1
	for _, c := range ins.Cabinets {
		layouts *= c.Cap + 1
	}
	permFactor := 1
	if n := len(ins.Permits); n > 0 {
		permFactor = 1 << uint(n)
	}
	return layouts * permFactor
}
