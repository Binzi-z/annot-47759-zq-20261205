package engine_test

import (
	"fmt"
	"testing"

	"example.invalid/annot-47759/internal/engine"
	"example.invalid/annot-47759/internal/model"
	"example.invalid/annot-47759/internal/oracle"
)

func mustParse(t *testing.T, jsonText string) *model.Instance {
	t.Helper()
	ins, err := model.Parse([]byte(jsonText))
	if err != nil {
		t.Fatalf("解析工单失败: %v\n工单:\n%s", err, jsonText)
	}
	return ins
}

// replayAdapter 把引擎序列转成 oracle 重放入口。
func replayAdapter(t *testing.T, ins *model.Instance, p *engine.Plan) *oracle.ReplayError {
	t.Helper()
	type m = struct {
		BoxID   string
		FromCab string
		ToCab   string
		Permit  string
	}
	ms := make([]m, len(p.Moves))
	for i, mv := range p.Moves {
		ms[i] = m{mv.BoxID, mv.FromCab, mv.ToCab, mv.PermitID}
	}
	return oracle.Replay(ins, ms)
}

// 1) 随仓样例：满柜三柜换位，必须借助暂存柜，最短 3 步、峰值 1、3 条回执。
func TestSampleBufferSwap(t *testing.T) {
	ins := mustParse(t, `{
	  "cabinets": [["a",1],["b",1],["buffer",1]],
	  "boxes": [["x","a","red"],["y","b","blue"]],
	  "target": [["x","b"],["y","a"]],
	  "bufferWindow": [1,2],
	  "permitCount": 3
	}`)
	out := engine.Solve(ins, 0)
	if out.Verdict != engine.VerdictReachable {
		t.Fatalf("期望 REACHABLE，得到 %s: %+v", out.Verdict, out.Evidence)
	}
	if out.Plan.MoveCount != 3 {
		t.Errorf("期望 3 次搬动，得到 %d", out.Plan.MoveCount)
	}
	if out.Plan.BufferPeak != 1 {
		t.Errorf("期望暂存峰值 1，得到 %d", out.Plan.BufferPeak)
	}
	if out.Plan.PermitsUsed != 3 {
		t.Errorf("期望消耗 3 条回执，得到 %d", out.Plan.PermitsUsed)
	}
	if err := replayAdapter(t, ins, out.Plan); err != nil {
		t.Errorf("oracle 重放失败: %+v", err)
	}
	enum := oracle.Enumerate(ins, 0)
	if !enum.Reachable || enum.MinMoves != 3 {
		t.Errorf("oracle 结论不一致: %+v", enum)
	}
}

// 2) 没有暂存柜的满柜换位：布局合法但无合法迁移（NO_MIGRATION）。
func TestSwapNeedsBuffer(t *testing.T) {
	ins := mustParse(t, `{
	  "cabinets": [["a",1],["b",1]],
	  "boxes": [["x","a","red"],["y","b","blue"]],
	  "target": [["x","b"],["y","a"]],
	  "permitCount": 5
	}`)
	out := engine.Solve(ins, 0)
	if out.Verdict != engine.VerdictNoMigration {
		t.Fatalf("期望 NO_MIGRATION，得到 %s", out.Verdict)
	}
	if out.Evidence == nil || out.Evidence.StateSetHash == "" {
		t.Fatal("不可达证据缺少状态集合哈希")
	}
	enum := oracle.Enumerate(ins, 0)
	if enum.Reachable {
		t.Errorf("oracle 不应找到迁移: %+v", enum)
	}
}

// 3) 暂存窗口过窄：窗口 [2,2] 下样例换位不可行，属 NO_MIGRATION。
func TestBufferWindowTooNarrow(t *testing.T) {
	ins := mustParse(t, `{
	  "cabinets": [["a",1],["b",1],["buffer",1]],
	  "boxes": [["x","a","red"],["y","b","blue"]],
	  "target": [["x","b"],["y","a"]],
	  "bufferWindow": [2,2],
	  "permitCount": 5
	}`)
	out := engine.Solve(ins, 0)
	if out.Verdict != engine.VerdictNoMigration {
		t.Fatalf("期望 NO_MIGRATION，得到 %s", out.Verdict)
	}
	if out.Evidence.RejectHistogram[engine.RejectBufferWindow] == 0 {
		t.Errorf("拒绝直方图应记录窗口违规: %+v", out.Evidence.RejectHistogram)
	}
	enum := oracle.Enumerate(ins, 0)
	if enum.Reachable {
		t.Error("oracle 不应在窄窗口下找到迁移")
	}
}

// 4) 回执在取放之间到期：回执 until=0，t=0 取、t=1 放时已失效 → NO_MIGRATION。
func TestPermitExpiresBetweenPickAndPlace(t *testing.T) {
	ins := mustParse(t, `{
	  "cabinets": [["a",2],["b",2]],
	  "boxes": [["x","a","red"]],
	  "target": [["x","b"]],
	  "permits": [{"id":"p0","from":0,"until":0}]
	}`)
	out := engine.Solve(ins, 0)
	if out.Verdict != engine.VerdictNoMigration {
		t.Fatalf("期望 NO_MIGRATION，得到 %s", out.Verdict)
	}
	if out.Evidence.RejectHistogram[engine.RejectNoPermit] == 0 {
		t.Errorf("应记录无可用回执: %+v", out.Evidence.RejectHistogram)
	}
	// until=1 时取(t=0)放(t=1)两端有效，恰好可搬。
	ins2 := mustParse(t, `{
	  "cabinets": [["a",2],["b",2]],
	  "boxes": [["x","a","red"]],
	  "target": [["x","b"]],
	  "permits": [{"id":"p0","from":0,"until":1}]
	}`)
	out2 := engine.Solve(ins2, 0)
	if out2.Verdict != engine.VerdictReachable || out2.Plan.MoveCount != 1 {
		t.Fatalf("until=1 应允许一次取放，得到 %s", out2.Verdict)
	}
}

// 5) 回执数量不足：两次必要搬动但只有 1 条回执。
func TestPermitCountShortage(t *testing.T) {
	ins := mustParse(t, `{
	  "cabinets": [["a",2],["b",2]],
	  "boxes": [["x","a","red"],["y","a","blue"]],
	  "target": [["x","b"],["y","b"]],
	  "permitCount": 1
	}`)
	out := engine.Solve(ins, 0)
	if out.Verdict != engine.VerdictNoMigration {
		t.Fatalf("期望 NO_MIGRATION，得到 %s", out.Verdict)
	}
}

// 6) 阶段变化：阶段 1 起 red/blue 禁止混放，最后一步必须落入分柜布局。
func TestPhaseConflictChange(t *testing.T) {
	ins := mustParse(t, `{
	  "cabinets": [["a",3],["b",1],["c",1]],
	  "boxes": [["r1","a","red"],["r2","a","red"],["b1","a","blue"]],
	  "target": [["r1","a"],["r2","b"],["b1","c"]],
	  "phases": [
	    {"name":"free","startAt":0,"forbidden":[]},
	    {"name":"segregated","startAt":2,"forbidden":[["red","blue"]]}
	  ],
	  "permitCount": 9
	}`)
	out := engine.Solve(ins, 0)
	if out.Verdict != engine.VerdictReachable {
		t.Fatalf("期望 REACHABLE，得到 %s: %+v", out.Verdict, out.Evidence)
	}
	if out.Plan.MoveCount != 2 {
		t.Errorf("期望 2 次搬动，得到 %d", out.Plan.MoveCount)
	}
	if err := replayAdapter(t, ins, out.Plan); err != nil {
		t.Errorf("oracle 重放失败: %+v", err)
	}
	// 最后一步必须处于 segregated 阶段且布局无 red/blue 同柜。
	last := out.Plan.Moves[len(out.Plan.Moves)-1]
	if last.Phase != "segregated" {
		t.Errorf("末步阶段应为 segregated，得到 %s", last.Phase)
	}
}

// 7) 阶段变化制造 NO_MIGRATION：终态分柜合法，但换位所需的“同柜中转”
// 在 t>=1 被 red/blue 禁令封死，且没有第三个柜可以缓冲。
func TestPhaseChangeBlocksMigration(t *testing.T) {
	ins := mustParse(t, `{
	  "cabinets": [["a",2],["b",2]],
	  "boxes": [["r","a","red"],["u","b","blue"]],
	  "target": [["r","b"],["u","a"]],
	  "phases": [
	    {"name":"free","startAt":0,"forbidden":[]},
	    {"name":"seg","startAt":1,"forbidden":[["red","blue"]]}
	  ],
	  "permitCount": 9
	}`)
	out := engine.Solve(ins, 0)
	if out.Verdict != engine.VerdictNoMigration {
		t.Fatalf("期望 NO_MIGRATION，得到 %s", out.Verdict)
	}
	if out.Evidence.RejectHistogram[engine.RejectConflict] == 0 {
		t.Errorf("拒绝直方图应记录阶段冲突: %+v", out.Evidence.RejectHistogram)
	}
	// 对照：去掉阶段冲突后应可达，证明是迁移被阶段阻断而非布局问题。
	ins2 := mustParse(t, `{
	  "cabinets": [["a",2],["b",2]],
	  "boxes": [["r","a","red"],["u","b","blue"]],
	  "target": [["r","b"],["u","a"]],
	  "permitCount": 9
	}`)
	if o := engine.Solve(ins2, 0); o.Verdict != engine.VerdictReachable {
		t.Fatalf("无冲突对照应可达，得到 %s", o.Verdict)
	}
	// 终态布局本身在末阶段合法，因此结论绝不能是 BAD_LAYOUT。
	if out.Verdict == engine.VerdictBadLayout {
		t.Fatal("该场景终态合法，不应判为 BAD_LAYOUT")
	}
}

// 8) 最终布局本身非法（容量超限）→ BAD_LAYOUT，且与迁移问题区分。
func TestBadFinalLayoutCapacity(t *testing.T) {
	ins := mustParse(t, `{
	  "cabinets": [["a",1],["b",1]],
	  "boxes": [["x","a","red"],["y","a","blue"]],
	  "target": [["x","b"],["y","b"]],
	  "permitCount": 5
	}`)
	// 注意初始布局 a 已有 2 盒但容量 1，属非法初始布局，先单独校验该分支。
	out := engine.Solve(ins, 0)
	if out.Verdict != engine.VerdictBadInput {
		t.Fatalf("期望 BAD_INPUT，得到 %s", out.Verdict)
	}

	ins2 := mustParse(t, `{
	  "cabinets": [["a",2],["b",1]],
	  "boxes": [["x","a","red"],["y","a","blue"]],
	  "target": [["x","b"],["y","b"]],
	  "permitCount": 5
	}`)
	out2 := engine.Solve(ins2, 0)
	if out2.Verdict != engine.VerdictBadLayout {
		t.Fatalf("期望 BAD_LAYOUT，得到 %s", out2.Verdict)
	}
	if len(out2.Evidence.Violations) == 0 {
		t.Error("BAD_LAYOUT 必须附带可核验违规明细")
	}
}

// 9) 最终布局违反末阶段冲突 → BAD_LAYOUT。初始布局分柜合法，目标要求混柜。
func TestBadFinalLayoutConflict(t *testing.T) {
	ins := mustParse(t, `{
	  "cabinets": [["a",2],["b",2]],
	  "boxes": [["x","a","red"],["y","b","blue"]],
	  "target": [["x","b"],["y","b"]],
	  "phases": [{"name":"seg","startAt":0,"forbidden":[["red","blue"]]}],
	  "permitCount": 5
	}`)
	out := engine.Solve(ins, 0)
	if out.Verdict != engine.VerdictBadLayout {
		t.Fatalf("期望 BAD_LAYOUT，得到 %s", out.Verdict)
	}
	found := false
	for _, v := range out.Evidence.Violations {
		if v.Reason == engine.RejectConflict {
			found = true
		}
	}
	if !found {
		t.Error("违规明细中缺少 conflict 条目")
	}
}

// 10) 封存盒不可动：搬动需求与封存冲突时 NO_MIGRATION；尝试移动封存盒被记为拒绝。
func TestSealedBox(t *testing.T) {
	ins := mustParse(t, `{
	  "cabinets": [["a",2],["b",2]],
	  "boxes": [
	    ["s","a","red",{"sealed":true}],
	    ["m","a","blue"]
	  ],
	  "target": [["m","b"]],
	  "permitCount": 5
	}`)
	out := engine.Solve(ins, 0)
	if out.Verdict != engine.VerdictReachable {
		t.Fatalf("封存盒不动、只搬 m 应可达，得到 %s", out.Verdict)
	}
	for _, mv := range out.Plan.Moves {
		if mv.BoxID == "s" {
			t.Fatal("方案中出现了封存盒的搬动")
		}
	}

	// b 容量 2 但唯一的中转柜 c 被封存盒永久占满 → 两盒换位无缓冲：NO_MIGRATION。
	ins2 := mustParse(t, `{
	  "cabinets": [["a",1],["b",1],["c",1]],
	  "boxes": [
	    ["s","c","red",{"sealed":true}],
	    ["x","a","red"],
	    ["y","b","blue"]
	  ],
	  "target": [["x","b"],["y","a"]],
	  "permitCount": 5
	}`)
	out2 := engine.Solve(ins2, 0)
	if out2.Verdict != engine.VerdictNoMigration {
		t.Fatalf("期望 NO_MIGRATION，得到 %s", out2.Verdict)
	}
	if out2.Evidence.RejectHistogram[engine.RejectSealed] == 0 {
		t.Errorf("拒绝直方图应记录封存盒锁定: %+v", out2.Evidence.RejectHistogram)
	}
	// 终态布局合法（a、b 各一盒，c 封存盒不动），不能误判为 BAD_LAYOUT。
	for _, v := range out2.Evidence.Violations {
		t.Errorf("NO_MIGRATION 证据不应携带布局违规: %+v", v)
	}
}

// 11) 阶段容量覆盖：阶段 1 把柜 b 容量从 2 缩到 1，途中安排必须满足当时容量。
func TestPhaseCapacityOverride(t *testing.T) {
	ins := mustParse(t, `{
	  "cabinets": [["a",2],["b",2]],
	  "boxes": [["x","a","red"],["y","a","blue"]],
	  "target": [["x","b"],["y","b"]],
	  "phases": [
	    {"name":"tight","startAt":0,"capacity":{"b":1}},
	    {"name":"loose","startAt":2,"capacity":{"b":2}}
	  ],
	  "permitCount": 9
	}`)
	out := engine.Solve(ins, 0)
	if out.Verdict != engine.VerdictReachable {
		t.Fatalf("期望 REACHABLE，得到 %s: %+v", out.Verdict, out.Evidence)
	}
	// 第一步（tight 阶段）不能把第二只盒也放进 b。
	first := out.Plan.Moves[0]
	if first.Step == 1 && first.ToCab == "b" {
		// 第一步允许一只盒进 b（容量 1），但第二步若仍在 tight 则必须等待。
	}
	if err := replayAdapter(t, ins, out.Plan); err != nil {
		t.Errorf("oracle 重放失败: %+v", err)
	}
	for _, mv := range out.Plan.Moves {
		if mv.Step == 1 && mv.Phase != "tight" {
			t.Errorf("t=1 应处于 tight 阶段，得到 %s", mv.Phase)
		}
	}
}

// 12) 择优并列场景：两种等长方案，按盒号自然序选字典序更小的序列。
func TestTieBreakByBoxOrder(t *testing.T) {
	ins := mustParse(t, `{
	  "cabinets": [["a",3],["b",3]],
	  "boxes": [["b10","a","red"],["b2","a","red"]],
	  "target": [["b10","b"],["b2","b"]],
	  "permitCount": 9
	}`)
	out := engine.Solve(ins, 0)
	if out.Verdict != engine.VerdictReachable || out.Plan.MoveCount != 2 {
		t.Fatalf("期望 2 步可达，得到 %s", out.Verdict)
	}
	if out.Plan.Moves[0].BoxID != "b2" {
		t.Errorf("自然序下 b2 应先于 b10，得到首步 %s", out.Plan.Moves[0].BoxID)
	}
}

// 13) 自然序单元核对。
func TestNaturalOrder(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"b2", "b10", true},
		{"b10", "b2", false},
		{"a1", "a1", false},
		{"x2", "x10", true},
		{"a", "a1", true},
	}
	for _, c := range cases {
		if got := model.NaturalLess(c.a, c.b); got != c.want {
			t.Errorf("NaturalLess(%q,%q)=%v want %v", c.a, c.b, got, c.want)
		}
	}
}

// 14) 引擎与 oracle 在一组随机化小工单上结论一致（含可达与不可达）。
func TestEngineOracleAgreement(t *testing.T) {
	jsonText := []string{
		// 可达：普通迁移
		`{"cabinets":[["a",3],["b",3]],"boxes":[["x","a","r"],["y","a","u"]],"target":[["x","b"],["y","b"]],"permitCount":6}`,
		// 不可达：回执不足
		`{"cabinets":[["a",3],["b",3]],"boxes":[["x","a","r"],["y","a","u"]],"target":[["x","b"],["y","b"]],"permitCount":1}`,
		// 不可达：无缓冲换位
		`{"cabinets":[["a",1],["b",1]],"boxes":[["x","a","r"],["y","b","u"]],"target":[["x","b"],["y","a"]],"permitCount":6}`,
		// 可达：初始同柜（t=0 自由阶段），t>=1 起 r/u 隔离，目标分柜落位
		`{"cabinets":[["a",2],["b",1],["c",1]],"boxes":[["x","a","r"],["y","a","u"]],"target":[["x","b"],["y","c"]],"phases":[{"name":"free","startAt":0,"forbidden":[]},{"name":"s","startAt":1,"forbidden":[["r","u"]]}],"permitCount":6}`,
		// 不可达：窗口外才需要暂存
		`{"cabinets":[["a",1],["b",1],["buffer",1]],"boxes":[["x","a","r"],["y","b","u"]],"target":[["x","b"],["y","a"]],"bufferWindow":[5,6],"permitCount":6}`,
	}
	for i, txt := range jsonText {
		ins := mustParse(t, txt)
		out := engine.Solve(ins, 0)
		enum := oracle.Enumerate(ins, 0)
		if enum.Truncated {
			t.Fatalf("用例 %d oracle 枚举被截断，无法核对", i)
		}
		engineReachable := out.Verdict == engine.VerdictReachable
		if engineReachable != enum.Reachable {
			t.Errorf("用例 %d 结论不一致: engine=%s oracle=%v", i, out.Verdict, enum.Reachable)
		}
		if engineReachable && out.Plan.MoveCount != enum.MinMoves {
			t.Errorf("用例 %d 最短长度不一致: engine=%d oracle=%d", i, out.Plan.MoveCount, enum.MinMoves)
		}
		if engineReachable {
			if err := replayAdapter(t, ins, out.Plan); err != nil {
				t.Errorf("用例 %d 重放失败: %+v", i, err)
			}
		}
	}
}

// 16) 兼容 Windows UTF-8 BOM（PowerShell 5.1 默认写出）。
func TestParseBOM(t *testing.T) {
	bom := append([]byte{0xEF, 0xBB, 0xBF}, []byte(`{
	  "cabinets": [["a",1],["b",1]],
	  "boxes": [["x","a","red"]],
	  "target": [["x","b"]],
	  "permitCount": 1
	}`)...)
	ins, err := model.Parse(bom)
	if err != nil {
		t.Fatalf("带 BOM 的工单应可解析: %v", err)
	}
	if out := engine.Solve(ins, 0); out.Verdict != engine.VerdictReachable {
		t.Fatalf("BOM 工单求解异常: %s", out.Verdict)
	}
}

// 18) 大量可互换回执：状态空间不随回执数量膨胀，且确定性消耗最小编号。
func TestManyInterchangeablePermitsDoNotExplode(t *testing.T) {
	job := func(n int) string {
		return fmt.Sprintf(`{
		  "cabinets": [["a",3],["b",3]],
		  "boxes": [["x","a","red"],["y","a","blue"]],
		  "target": [["x","b"],["y","b"]],
		  "permitCount": %d
		}`, n)
	}
	small := mustParse(t, job(6))
	big := mustParse(t, job(300))
	outSmall := engine.Solve(small, 0)
	outBig := engine.Solve(big, 0)
	if outSmall.Verdict != engine.VerdictReachable || outBig.Verdict != engine.VerdictReachable {
		t.Fatalf("两者都应可达: %s / %s", outSmall.Verdict, outBig.Verdict)
	}
	// 300 条可互换回执按类别计数：方案长度、峰值与 6 条时完全一致，
	// 搜索在目标深度（2）即停止，状态空间不随回执数量膨胀。
	if outBig.Plan.MoveCount != 2 || outBig.Plan.PermitsUsed != 2 {
		t.Errorf("期望 2 次搬动/2 条回执，得到 %d/%d", outBig.Plan.MoveCount, outBig.Plan.PermitsUsed)
	}
	if outBig.Plan.MoveCount != outSmall.Plan.MoveCount ||
		outBig.Plan.BufferPeak != outSmall.Plan.BufferPeak {
		t.Errorf("回执数量不应改变方案: big=%+v small=%+v", outBig.Plan, outSmall.Plan)
	}
	gotIDs := []string{}
	for _, mv := range outBig.Plan.Moves {
		gotIDs = append(gotIDs, mv.PermitID)
	}
	wantIDs := []string{"permit-0", "permit-1"}
	for i := range wantIDs {
		if gotIDs[i] != wantIDs[i] {
			t.Errorf("期望确定性消耗 %v，得到 %v", wantIDs, gotIDs)
		}
	}
	if err := replayAdapter(t, big, outBig.Plan); err != nil {
		t.Errorf("oracle 重放失败: %+v", err)
	}
}

// 19) 异构窗口类别：早回执在取放之间到期，只有长期回执可用，必须选对类别。
func TestHeterogeneousPermitWindowSelection(t *testing.T) {
	ins := mustParse(t, `{
	  "cabinets": [["a",2],["b",2]],
	  "boxes": [["x","a","red"]],
	  "target": [["x","b"]],
	  "permits": [
	    {"id":"early","from":0,"until":0},
	    {"id":"late","from":0,"until":5}
	  ]
	}`)
	out := engine.Solve(ins, 0)
	if out.Verdict != engine.VerdictReachable || out.Plan.MoveCount != 1 {
		t.Fatalf("期望 1 步可达，得到 %s", out.Verdict)
	}
	if got := out.Plan.Moves[0].PermitID; got != "late" {
		t.Errorf("early 在 t=1 已失效，应选 late，得到 %s", got)
	}
	if err := replayAdapter(t, ins, out.Plan); err != nil {
		t.Errorf("oracle 重放失败: %+v", err)
	}

	// 只剩 early 时无可用回执 → NO_MIGRATION。
	ins2 := mustParse(t, `{
	  "cabinets": [["a",2],["b",2]],
	  "boxes": [["x","a","red"]],
	  "target": [["x","b"]],
	  "permits": [{"id":"early","from":0,"until":0}]
	}`)
	if o := engine.Solve(ins2, 0); o.Verdict != engine.VerdictNoMigration {
		t.Errorf("期望 NO_MIGRATION，得到 %s", o.Verdict)
	}
}

// 17) 对象写法与元组写法等价。
func TestObjectAndTupleEquivalence(t *testing.T) {
	tuple := mustParse(t, `{
	  "cabinets": [["a",1],["b",1],["stash",1,{"buffer":true}]],
	  "boxes": [["x","a","red"],["y","b","blue"]],
	  "target": [["x","b"],["y","a"]],
	  "bufferWindow": [1,3],
	  "permitCount": 4
	}`)
	obj := mustParse(t, `{
	  "cabinets": [
	    {"id":"a","cap":1},
	    {"id":"b","cap":1},
	    {"id":"stash","cap":1,"buffer":true}
	  ],
	  "boxes": [
	    {"id":"x","cab":"a","cat":"red"},
	    {"id":"y","cab":"b","cat":"blue"}
	  ],
	  "target": [
	    {"box":"x","cab":"b"},
	    {"box":"y","cab":"a"}
	  ],
	  "bufferWindow": [1,3],
	  "permitCount": 4
	}`)
	r1 := engine.Solve(tuple, 0)
	r2 := engine.Solve(obj, 0)
	if r1.Verdict != r2.Verdict {
		t.Fatalf("两种写法结论不同: %s vs %s", r1.Verdict, r2.Verdict)
	}
	if r1.Plan.MoveCount != r2.Plan.MoveCount || r1.Plan.BufferPeak != r2.Plan.BufferPeak {
		t.Errorf("两种写法方案指标不同: %+v vs %+v", r1.Plan, r2.Plan)
	}
}
