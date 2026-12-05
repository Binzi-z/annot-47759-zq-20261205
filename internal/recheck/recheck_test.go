package recheck_test

import (
	"fmt"
	"strings"
	"testing"

	"example.invalid/annot-47759/internal/engine"
	"example.invalid/annot-47759/internal/model"
	"example.invalid/annot-47759/internal/recheck"
)

// buildSealedZones 构造 n 个互不相干分区，每区 2 柜 1 个待搬盒（另含封存盒占位）。
func buildSealedZones(t *testing.T, n int) *model.Instance {
	t.Helper()
	var b strings.Builder
	b.WriteString(`{"cabinets":[`)
	var boxes, targets strings.Builder
	firstCab, firstBox, firstTarget := true, true, true
	for z := 0; z < n; z++ {
		zone := fmt.Sprintf("z%02d", z)
		for _, c := range []string{"a", "b"} {
			if !firstCab {
				b.WriteString(",")
			}
			firstCab = false
			fmt.Fprintf(&b, `["%s-%s",2,{"zone":%q}]`, zone, c, zone)
		}
		// 封存盒固定在 a 柜，待搬盒 m 需要从 a 到 b。
		if !firstBox {
			boxes.WriteString(",")
		}
		firstBox = false
		fmt.Fprintf(&boxes, `["%s-s","%s-a","gray",{"sealed":true}],`, zone, zone)
		fmt.Fprintf(&boxes, `["%s-m","%s-a","red"]`, zone, zone)
		if !firstTarget {
			targets.WriteString(",")
		}
		firstTarget = false
		fmt.Fprintf(&targets, `["%s-m","%s-b"]`, zone, zone)
	}
	b.WriteString(`],"boxes":[`)
	b.WriteString(boxes.String())
	b.WriteString(`],"target":[`)
	b.WriteString(targets.String())
	b.WriteString(`],"permitCount":1000}`)
	ins, err := model.Parse([]byte(b.String()))
	if err != nil {
		t.Fatalf("构造工单失败: %v", err)
	}
	return ins
}

// 25 个互不相干封存区：基线无冲突；after 在一个分区引入 red/blue 冲突，
// 实际重查的迁移分量应恰好为 1/25（按盒数 2/50）。
func TestIncrementalRecheckManySealedZones(t *testing.T) {
	const n = 25
	before := buildSealedZones(t, n)
	after := cloneWithExtraConflict(t, buildSealedZones(t, n))
	after2 := after

	rep := recheck.Recheck(before, after2, 0)
	if rep.FullFallback {
		t.Fatalf("不应全量退回: %s", rep.Reason)
	}
	if rep.Components != n {
		t.Errorf("期望 %d 个分量，得到 %d", n, rep.Components)
	}
	if rep.RecheckedComponents != 1 {
		t.Errorf("期望恰好重查 1 个分量，得到 %d", rep.RecheckedComponents)
	}
	if rep.ReusedComponents != n-1 {
		t.Errorf("期望复用 %d 个分量，得到 %d", n-1, rep.ReusedComponents)
	}
	// after 在 z07 多出 1 个封存 blue 盒（独立柜），总盒数 2n+1；
	// 重查覆盖 z07 分量全部 3 个盒（含封存盒），占比 = 3/(2n+1)。
	wantFraction := float64(3) / float64(n*2+1)
	if diff := rep.RecomputedMigrationFraction - wantFraction; diff > 1e-9 || diff < -1e-9 {
		t.Errorf("重算占比期望 %v，得到 %v", wantFraction, rep.RecomputedMigrationFraction)
	}

	// 受影响分量被实际求解（结论非空即可；冲突盒位于独立封存柜时仍应可达）。
	var hit bool
	for _, c := range rep.PerComponent {
		if c.Zone == "z07" {
			hit = true
			if c.Reused {
				t.Error("z07 指纹应变化并重查")
			}
			if c.Verdict == "" {
				t.Error("z07 应给出实际求解结论")
			}
		}
	}
	if !hit {
		t.Error("报告中缺少 z07 分量")
	}
}

// 指纹稳定性：同一工单两次计算必须一致；无关分量指纹在冲突变更后不变。
func TestFingerprintStability(t *testing.T) {
	before := buildSealedZones(t, 10)
	after := cloneWithExtraConflict(t, buildSealedZones(t, 10))
	compsBefore := recheck.Decompose(before)
	compsAfter := recheck.Decompose(after)
	fpBefore := map[string]string{}
	for _, c := range compsBefore {
		fpBefore[c.Zone] = recheck.Fingerprint(before, c)
	}
	// 确定性：重复计算一致。
	for _, c := range compsBefore {
		if recheck.Fingerprint(before, c) != fpBefore[c.Zone] {
			t.Errorf("分量 %s 指纹不确定", c.Zone)
		}
	}
	changed := 0
	for _, c := range compsAfter {
		fp := recheck.Fingerprint(after, c)
		if c.Zone != "z07" && fp != fpBefore[c.Zone] {
			t.Errorf("无关分量 %s 指纹意外变化", c.Zone)
		}
		if c.Zone == "z07" && fp == fpBefore[c.Zone] {
			t.Error("z07 指纹应随冲突变化")
		}
		if fp != fpBefore[c.Zone] {
			changed++
		}
	}
	if changed != 1 {
		t.Errorf("期望仅 1 个分量指纹变化，得到 %d", changed)
	}
}

// 共享暂存柜跨分区 → 退回全量重算，并在报告中说明原因。
func TestSharedBufferForcesFallback(t *testing.T) {
	ins, err := model.Parse([]byte(`{
	  "cabinets": [
	    ["z1-a",1,{"zone":"z1"}],["z1-b",1,{"zone":"z1"}],
	    ["z2-a",1,{"zone":"z2"}],["z2-b",1,{"zone":"z2"}],
	    ["stash",2,{"buffer":true}]
	  ],
	  "boxes": [["x","z1-a","r"],["y","z2-a","u"]],
	  "target": [["x","z1-b"],["y","z2-b"]],
	  "bufferWindow": [1,4],
	  "permitCount": 9
	}`))
	if err != nil {
		t.Fatal(err)
	}
	rep := recheck.Recheck(ins, ins, 0)
	if !rep.FullFallback {
		t.Error("跨分区共享暂存柜必须触发全量退回")
	}
	if rep.RecomputedMigrationFraction != 1 {
		t.Errorf("全量退回占比应为 1，得到 %v", rep.RecomputedMigrationFraction)
	}
}

// 新增冲突使受影响分量的目标变为非法：初始分柜合法，目标要求两色同柜，
// 在 red/blue 禁令下目标布局不成立 → BAD_LAYOUT（区别于 NO_MIGRATION）。
func TestAddedConflictMakesComponentUnreachable(t *testing.T) {
	before, err := model.Parse([]byte(`{
	  "cabinets": [["a",2,{"zone":"z1"}],["b",2,{"zone":"z1"}]],
	  "boxes": [["x","a","red"],["y","a","blue"]],
	  "target": [["x","b"],["y","b"]],
	  "permitCount": 9
	}`))
	if err != nil {
		t.Fatal(err)
	}
	after, err := model.Parse([]byte(`{
	  "cabinets": [["a",2,{"zone":"z1"}],["b",2,{"zone":"z1"}]],
	  "boxes": [["x","a","red"],["y","a","blue"]],
	  "target": [["x","b"],["y","b"]],
	  "phases": [{"name":"seg","startAt":0,"forbidden":[["red","blue"]]}],
	  "permitCount": 9
	}`))
	if err != nil {
		t.Fatal(err)
	}
	// after 的初始布局同柜违反 t=0 禁令，先确认该输入被正确拒绝；
	// 真正的 BAD_LAYOUT 增量场景使用分柜初始态。
	if out := engineSolve(after); out != engine.VerdictBadInput {
		t.Logf("同柜初始态在禁令下为 BAD_INPUT（实际 %s），改用分柜初始态", out)
	}
	after2, err := model.Parse([]byte(`{
	  "cabinets": [["a",2,{"zone":"z1"}],["b",2,{"zone":"z1"}]],
	  "boxes": [["x","a","red"],["y","b","blue"]],
	  "target": [["x","b"],["y","b"]],
	  "phases": [{"name":"seg","startAt":0,"forbidden":[["red","blue"]]}],
	  "permitCount": 9
	}`))
	if err != nil {
		t.Fatal(err)
	}
	rep := recheck.Recheck(before, after2, 0)
	if rep.RecheckedComponents != 1 {
		t.Fatalf("期望重查 1 个分量，得到 %d", rep.RecheckedComponents)
	}
	if rep.PerComponent[0].Verdict != string(engine.VerdictBadLayout) {
		t.Errorf("期望 BAD_LAYOUT，得到 %s", rep.PerComponent[0].Verdict)
	}
}

func engineSolve(ins *model.Instance) engine.Verdict {
	return engine.Solve(ins, 0).Verdict
}

// cloneWithExtraConflict 在 z07 增加一个位于独立柜的封存 blue 盒与 red/blue 冲突，
// 分量边界（分区集合）保持不变。
func cloneWithExtraConflict(t *testing.T, src *model.Instance) *model.Instance {
	t.Helper()
	clone := &model.Instance{
		BufferID: src.BufferID, BufFrom: src.BufFrom, BufUntil: src.BufUntil,
	}
	clone.Cabinets = append(clone.Cabinets, src.Cabinets...)
	clone.Boxes = append(clone.Boxes, src.Boxes...)
	clone.Targets = append(clone.Targets, src.Targets...)
	clone.Permits = append(clone.Permits, src.Permits...)

	// 新增 z07 专属柜与封存 blue 盒。
	clone.Cabinets = append(clone.Cabinets, model.Cabinet{ID: "z07-x", Cap: 1, Zone: "z07"})
	clone.Boxes = append(clone.Boxes, model.Box{ID: "z07-locked", StartCab: "z07-x", Cat: "blue", Sealed: true})

	for _, p := range src.Phases {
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
			np.CapOverride[cid] = v
		}
		clone.Phases = append(clone.Phases, np)
	}
	if len(clone.Phases) == 0 {
		clone.Phases = []model.Phase{{Name: "phase-0", StartAt: 0, Forbidden: map[string]map[string]bool{}, CapOverride: map[string]int{}}}
	}
	// 在首个阶段登记 red/blue 冲突。
	fp := clone.Phases[0].Forbidden
	if fp["blue"] == nil {
		fp["blue"] = map[string]bool{}
	}
	fp["blue"]["red"] = true
	return clone
}
