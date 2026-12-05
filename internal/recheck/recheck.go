// Package recheck 实现“增加一条冲突后实际重查多少迁移分量”的增量验收。
//
// 互不相干的封存区（不同 zone，且没有共享暂存柜/回执等全局资源）构成
// 独立分量：约束只在某个分量内变化时，其余分量的可达性结论与迁移序列
// 可以直接复用。约束内容用指纹（SHA-256）刻画，指纹不变即不重查；一旦
// 改动触及全局资源（暂存窗口、共享回执），退回全量重算并在报告中说明。
package recheck

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"

	"example.invalid/annot-47759/internal/engine"
	"example.invalid/annot-47759/internal/model"
)

// Component 是一个迁移分量（同一分区内的柜与盒）。
type Component struct {
	Zone       string
	CabinetIDs []string
	BoxIDs     []string
}

// ComponentStatus 是单个分量的增量重查结果。
type ComponentStatus struct {
	Zone        string `json:"zone"`
	Boxes       int    `json:"boxes"`
	Reused      bool   `json:"reused"`
	Fingerprint string `json:"fingerprint"`
	Verdict     string `json:"verdict,omitempty"`
	MoveCount   int    `json:"moveCount,omitempty"`
}

// Report 是一次增量重查的可核验摘要。
type Report struct {
	Components                  int               `json:"components"`
	RecheckedComponents         int               `json:"recheckedComponents"`
	ReusedComponents            int               `json:"reusedComponents"`
	RecheckedBoxes              int               `json:"recheckedBoxes"`
	TotalBoxes                  int               `json:"totalBoxes"`
	RecomputedMigrationFraction float64           `json:"recomputedMigrationFraction"`
	FullFallback                bool              `json:"fullFallback"`
	Reason                      string            `json:"reason,omitempty"`
	PerComponent                []ComponentStatus `json:"perComponent"`
}

// Decompose 按分区把工单拆成迁移分量。空分区柜归入 "neutral" 分量。
func Decompose(ins *model.Instance) []Component {
	byZone := map[string]*Component{}
	order := []string{}
	get := func(z string) *Component {
		if c, ok := byZone[z]; ok {
			return c
		}
		c := &Component{Zone: z}
		byZone[z] = c
		order = append(order, z)
		return c
	}
	for _, cab := range ins.Cabinets {
		z := cab.Zone
		if z == "" {
			z = "neutral"
		}
		c := get(z)
		c.CabinetIDs = append(c.CabinetIDs, cab.ID)
	}
	cabIdx := ins.CabinetIndex()
	for _, box := range ins.Boxes {
		z := ins.Cabinets[cabIdx[box.StartCab]].Zone
		if z == "" {
			z = "neutral"
		}
		c := get(z)
		c.BoxIDs = append(c.BoxIDs, box.ID)
	}
	out := make([]Component, 0, len(order))
	for _, z := range order {
		c := byZone[z]
		sort.Slice(c.CabinetIDs, func(i, j int) bool { return model.NaturalLess(c.CabinetIDs[i], c.CabinetIDs[j]) })
		sort.Slice(c.BoxIDs, func(i, j int) bool { return model.NaturalLess(c.BoxIDs[i], c.BoxIDs[j]) })
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool { return model.NaturalLess(out[i].Zone, out[j].Zone) })
	return out
}

// Fingerprint 计算分量在当前工单下的约束指纹。
// 回执是全局资源：其摘要被并入每个分量的指纹，回执一变则全部重查。
func Fingerprint(ins *model.Instance, comp Component) string {
	var sb strings.Builder
	sb.WriteString("zone=" + comp.Zone + "\n")
	for _, cid := range comp.CabinetIDs {
		for _, c := range ins.Cabinets {
			if c.ID == cid {
				fmt.Fprintf(&sb, "cab:%s cap=%d buffer=%v zone=%q\n", c.ID, c.Cap, c.Buffer, c.Zone)
			}
		}
	}
	boxSet := map[string]bool{}
	for _, bid := range comp.BoxIDs {
		boxSet[bid] = true
	}
	for _, bid := range comp.BoxIDs {
		for _, b := range ins.Boxes {
			if b.ID == bid {
				fmt.Fprintf(&sb, "box:%s start=%s cat=%s sealed=%v\n", b.ID, b.StartCab, b.Cat, b.Sealed)
			}
		}
	}
	tm := ins.TargetMap()
	for _, bid := range comp.BoxIDs {
		fmt.Fprintf(&sb, "target:%s=%s\n", bid, tm[bid])
	}
	// 阶段：只保留与本分量类别/柜有关的条目。
	catSet := map[string]bool{}
	for _, b := range ins.Boxes {
		if boxSet[b.ID] {
			catSet[b.Cat] = true
		}
	}
	cabSet := map[string]bool{}
	for _, cid := range comp.CabinetIDs {
		cabSet[cid] = true
	}
	for pi, p := range ins.Phases {
		// 阶段名只是标签，不构成约束；指纹只取序号、生效时刻与实际约束内容。
		fmt.Fprintf(&sb, "phase[%d] start=%d\n", pi, p.StartAt)
		var pairs []string
		for a, ms := range p.Forbidden {
			for b := range ms {
				// 只有两个类别都在本分量内实际出现，该冲突才可能在这里发生。
				if catSet[a] && catSet[b] {
					pairs = append(pairs, a+"|"+b)
				}
			}
		}
		sort.Strings(pairs)
		for _, pa := range pairs {
			sb.WriteString("forbid:" + pa + "\n")
		}
		var caps []string
		for cid, v := range p.CapOverride {
			if cabSet[cid] {
				caps = append(caps, fmt.Sprintf("%s=%d", cid, v))
			}
		}
		sort.Strings(caps)
		for _, cp := range caps {
			sb.WriteString("capov:" + cp + "\n")
		}
	}
	if ins.HasBuffer() && cabSet[ins.BufferID] {
		fmt.Fprintf(&sb, "buffer:%s window=[%d,%d]\n", ins.BufferID, ins.BufFrom, ins.BufUntil)
	}
	// 回执是全局资源，不并入多分区工单的单分量指纹（跨分区共享时由 Recheck
	// 退回全量）；单分区工单里回执即本分量资源，纳入指纹以捕获回执收紧。
	if singleZone(ins) {
		var ps []string
		for _, p := range ins.Permits {
			ps = append(ps, fmt.Sprintf("%s[%d,%d]", p.ID, p.From, p.Until))
		}
		sort.Strings(ps)
		sb.WriteString("permits:" + strings.Join(ps, ";") + "\n")
	}
	h := sha256.Sum256([]byte(sb.String()))
	return hex.EncodeToString(h[:])
}

func singleZone(ins *model.Instance) bool {
	zones := map[string]bool{}
	for _, c := range ins.Cabinets {
		zones[c.Zone] = true
	}
	return len(zones) <= 1
}

// Recheck 对比前后两份工单，按分量指纹决定重查范围并实际求解受影响分量。
// 分量集合变化或暂存柜被多个分量共享时退回全量重算。
func Recheck(before, after *model.Instance, nodeCap int) Report {
	beforeComps := Decompose(before)
	afterComps := Decompose(after)
	rep := Report{TotalBoxes: len(after.Boxes)}

	if !sameComponentSet(beforeComps, afterComps) {
		rep.FullFallback = true
		rep.Reason = "分区结构发生变化，分量边界不再一致"
		out := engine.Solve(after, nodeCap)
		rep.Components = len(afterComps)
		rep.RecheckedComponents = len(afterComps)
		rep.RecheckedBoxes = rep.TotalBoxes
		rep.RecomputedMigrationFraction = 1
		rep.PerComponent = allFallbackStatuses(after, afterComps, out.Verdict)
		return rep
	}
	if sharedBufferAcrossZones(after) {
		rep.FullFallback = true
		rep.Reason = "暂存柜被多个分区共享，属于全局资源，不能按分量复用"
		out := engine.Solve(after, nodeCap)
		rep.Components = len(afterComps)
		rep.RecheckedComponents = len(afterComps)
		rep.RecheckedBoxes = rep.TotalBoxes
		rep.RecomputedMigrationFraction = 1
		rep.PerComponent = allFallbackStatuses(after, afterComps, out.Verdict)
		return rep
	}

	rep.Components = len(afterComps)
	beforeFP := map[string]string{}
	for _, c := range beforeComps {
		beforeFP[c.Zone] = Fingerprint(before, c)
	}
	for _, c := range afterComps {
		fp := Fingerprint(after, c)
		st := ComponentStatus{Zone: c.Zone, Boxes: len(c.BoxIDs), Fingerprint: fp}
		if beforeFP[c.Zone] == fp {
			st.Reused = true
			rep.ReusedComponents++
		} else {
			sub := SubInstance(after, c)
			out := engine.Solve(sub, nodeCap)
			st.Reused = false
			st.Verdict = string(out.Verdict)
			if out.Plan != nil {
				st.MoveCount = out.Plan.MoveCount
			}
			rep.RecheckedComponents++
			rep.RecheckedBoxes += len(c.BoxIDs)
		}
		rep.PerComponent = append(rep.PerComponent, st)
	}
	if rep.TotalBoxes > 0 {
		rep.RecomputedMigrationFraction = float64(rep.RecheckedBoxes) / float64(rep.TotalBoxes)
	}
	return rep
}

// SubInstance 抽出单个分量对应的独立工单（用于独立求解与核对）。
// 分量内不共享全局回执时不附带回执限制，避免把全局资源错误地局部化。
func SubInstance(ins *model.Instance, comp Component) *model.Instance {
	cabSet := map[string]bool{}
	for _, cid := range comp.CabinetIDs {
		cabSet[cid] = true
	}
	boxSet := map[string]bool{}
	for _, bid := range comp.BoxIDs {
		boxSet[bid] = true
	}
	out := &model.Instance{
		BufferID: ins.BufferID, BufFrom: ins.BufFrom, BufUntil: ins.BufUntil,
	}
	for _, c := range ins.Cabinets {
		if cabSet[c.ID] {
			out.Cabinets = append(out.Cabinets, c)
		}
	}
	for _, b := range ins.Boxes {
		if boxSet[b.ID] {
			out.Boxes = append(out.Boxes, b)
		}
	}
	for _, t := range ins.Targets {
		if boxSet[t.BoxID] {
			out.Targets = append(out.Targets, t)
		}
	}
	for _, p := range ins.Phases {
		np := model.Phase{Name: p.Name, StartAt: p.StartAt, Forbidden: map[string]map[string]bool{}, CapOverride: map[string]int{}}
		for a, ms := range p.Forbidden {
			for b := range ms {
				if np.Forbidden[a] == nil {
					np.Forbidden[a] = map[string]bool{}
				}
				np.Forbidden[a][b] = true
			}
		}
		for cid, v := range p.CapOverride {
			if cabSet[cid] {
				np.CapOverride[cid] = v
			}
		}
		out.Phases = append(out.Phases, np)
	}
	// 仅当全部柜都在本分量内时才保留暂存窗口，否则窗口属于跨分量全局资源。
	if out.BufferID != "" && !cabSet[out.BufferID] {
		out.BufferID, out.BufFrom, out.BufUntil = "", 0, 0
	}
	return out
}

func sameComponentSet(a, b []Component) bool {
	if len(a) != len(b) {
		return false
	}
	am := map[string]bool{}
	for _, c := range a {
		am[c.Zone] = true
	}
	for _, c := range b {
		if !am[c.Zone] {
			return false
		}
	}
	return true
}

func sharedBufferAcrossZones(ins *model.Instance) bool {
	if !ins.HasBuffer() {
		return false
	}
	zones := map[string]bool{}
	for _, c := range ins.Cabinets {
		zones[c.Zone] = true
	}
	return len(zones) > 1
}

func allFallbackStatuses(ins *model.Instance, comps []Component, v engine.Verdict) []ComponentStatus {
	var out []ComponentStatus
	for _, c := range comps {
		out = append(out, ComponentStatus{
			Zone: c.Zone, Boxes: len(c.BoxIDs), Reused: false,
			Fingerprint: Fingerprint(ins, c), Verdict: string(v),
		})
	}
	return out
}
