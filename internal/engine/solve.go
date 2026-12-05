// Package engine 实现“逐步隔离”的搬柜搜索。
//
// 搜索在离散时钟上做 BFS：第一层到达目标的深度即最短搬动次数。同一布局
// 状态按“暂存峰值 + 各回执类别剩余数量”区分标签；相同窗口的回执视为可
// 互换的同一类别，只计数不记具体 id，从而避免大量同类回执造成的组合爆炸，
// 输出时确定性地选择类别内编号最小的回执。
package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"example.invalid/annot-47759/internal/model"
)

// Verdict 是验收结论。
type Verdict string

const (
	VerdictReachable   Verdict = "REACHABLE"    // 找到合法迁移
	VerdictBadLayout   Verdict = "BAD_LAYOUT"   // 最终布局本身不合法
	VerdictNoMigration Verdict = "NO_MIGRATION" // 布局合法但不存在合法迁移
	VerdictBadInput    Verdict = "BAD_INPUT"    // 工单或初始布局不合法
	VerdictCapExceeded Verdict = "SEARCH_CAP"   // 搜索触顶，未穷尽（不可作不可达结论）
)

// Move 是一次原子取放。PermitID 为空表示工单不限制回执。
type Move struct {
	Step     int    `json:"step"`
	BoxID    string `json:"box"`
	FromCab  string `json:"from"`
	ToCab    string `json:"to"`
	PermitID string `json:"permit,omitempty"`
	Phase    string `json:"phase"`
}

// Plan 是完整搬运序列及其指标。
type Plan struct {
	Moves       []Move `json:"moves"`
	MoveCount   int    `json:"moveCount"`
	BufferPeak  int    `json:"bufferPeak"`
	PermitsUsed int    `json:"permitsUsed"`
}

// Evidence 是可复验的不可达证据。
type Evidence struct {
	Kind            string         `json:"kind"`
	RejectHistogram map[string]int `json:"rejectHistogram"`
	ReachableStates int            `json:"reachableStates"`
	MaxDepth        int            `json:"maxDepth"`
	StateSetHash    string         `json:"stateSetHash"`
	Violations      []Violation    `json:"violations,omitempty"`
	Note            string         `json:"note,omitempty"`
	NodeCap         int            `json:"nodeCap,omitempty"`
	Horizon         int            `json:"horizon,omitempty"`
}

// Outcome 是一次验收的完整结果。
type Outcome struct {
	Verdict    Verdict   `json:"verdict"`
	Plan       *Plan     `json:"plan,omitempty"`
	Evidence   *Evidence `json:"evidence,omitempty"`
	LowerBound int       `json:"lowerBoundMoves"`
}

// DefaultNodeCap 是默认搜索节点上限。
const DefaultNodeCap = 2_000_000

// permitClass 把相同有效窗口 [From,Until] 的回执归为一类（可互换）。
type permitClass struct {
	From  int
	Until int
	IDs   []string // 该类别全部回执 id，已按自然序排列
}

// classes 把工单回执按窗口归类，类别顺序按 (from,until) 确定。
func buildPermitClasses(ins *model.Instance) []permitClass {
	type key struct{ from, until int }
	order := []key{}
	group := map[key][]string{}
	for _, p := range ins.Permits {
		k := key{p.From, p.Until}
		if _, ok := group[k]; !ok {
			order = append(order, k)
		}
		group[k] = append(group[k], p.ID)
	}
	sort.Slice(order, func(i, j int) bool {
		if order[i].from != order[j].from {
			return order[i].from < order[j].from
		}
		return order[i].until < order[j].until
	})
	classes := make([]permitClass, 0, len(order))
	for _, k := range order {
		ids := append([]string(nil), group[k]...)
		sort.Slice(ids, func(i, j int) bool { return model.NaturalLess(ids[i], ids[j]) })
		classes = append(classes, permitClass{From: k.from, Until: k.until, IDs: ids})
	}
	return classes
}

type label struct {
	parent *label
	move   *Move
	peak   int
	// rem[c] 为第 c 个回执类别剩余数量；nil/空表示工单不限制回执。
	rem []int
}

type group struct {
	state  State
	labels []*label
}

// Solve 对工单做离线验收。
func Solve(ins *model.Instance, nodeCap int) *Outcome {
	if nodeCap <= 0 {
		nodeCap = DefaultNodeCap
	}

	// 1) 初始布局必须合法，否则工单本身无效。
	init := InitialState(ins)
	if vs := CheckLayoutAt(ins, 0, init.CabOf); len(vs) > 0 {
		return &Outcome{
			Verdict:    VerdictBadInput,
			LowerBound: 0,
			Evidence: &Evidence{
				Kind: "illegal-initial-layout", Violations: vs,
				Note: "t=0 初始布局已违反隔离约束，无法开始迁移",
			},
		}
	}

	// 2) 先单独验证最终布局：区分“最终无合法布局”与“布局合法但无合法迁移”。
	goalCab, missing := TargetAssignment(ins)
	if len(missing) > 0 {
		return &Outcome{
			Verdict:    VerdictBadLayout,
			LowerBound: lowerBound(ins, init.CabOf),
			Evidence: &Evidence{
				Kind: "incomplete-target",
				Violations: []Violation{{
					Reason: "missing-target",
					Detail: fmt.Sprintf("非封存盒缺少目标: %v", missing),
				}},
			},
		}
	}
	lastPhase := len(ins.Phases) - 1
	violations := CheckLayoutPhase(ins, lastPhase, goalCab)
	// 最终暂存柜必须清空（暂存只服务于搬迁途中）。
	if ins.HasBuffer() {
		bufIdx := ins.CabinetIndex()[ins.BufferID]
		var left []string
		for bi, ci := range goalCab {
			if ci == bufIdx {
				left = append(left, ins.Boxes[bi].ID)
			}
		}
		if len(left) > 0 {
			violations = append(violations, Violation{
				Reason: RejectBufferWindow,
				Detail: fmt.Sprintf("最终布局仍占用暂存柜 %s: %v", ins.BufferID, left),
			})
		}
	}
	if len(violations) > 0 {
		return &Outcome{
			Verdict:    VerdictBadLayout,
			LowerBound: lowerBound(ins, init.CabOf),
			Evidence:   &Evidence{Kind: "illegal-final-layout", Violations: violations},
		}
	}

	// 3) 布局合法，做逐步隔离 BFS。
	return bfs(ins, init, goalCab, nodeCap)
}

func bfs(ins *model.Instance, init State, goalCab []int, nodeCap int) *Outcome {
	classes := buildPermitClasses(ins)
	first := &label{peak: bufferOccupancy(ins, init.CabOf)}
	if len(classes) > 0 {
		first.rem = make([]int, len(classes))
		for c, pc := range classes {
			first.rem[c] = len(pc.IDs)
		}
	}

	visited := map[string]*group{}
	initKey := stateKey(ins, init.CabOf, init.T, first.rem)
	queue := []*group{{state: init, labels: []*label{first}}}
	visited[initKey] = queue[0]

	hist := map[string]int{}
	// stateKeys 与 visited 共用同一 stateKey，每个新状态恰好入列一次，供证据哈希。
	stateKeys := []string{initKey}
	maxDepth, nodes := 0, 1
	// 有限视界：所有时变约束在 settleTime 之后静止；此后任意可行解都可
	// 去掉重复的“布局+回执计数”循环而不更差，因此超出视界的路径不可能
	// 是最短解，剪掉仍保持结论的穷尽性。
	settle := settleTime(ins)
	horizon := settle + layoutResourceCount(ins, classes)
	if horizon > nodeCap {
		horizon = nodeCap
	}
	// goalDepth<0 表示尚未发现目标；首次发现目标的 BFS 层就是最短搬动次数，
	// 此后只接受同一层的目标标签（用于在并列最优里选峰值/路径），不再向下扩展。
	goalDepth := -1
	var goalLabels []*label

	cabIdx := ins.CabinetIndex()
	boxIdx := ins.BoxIndex()
	bufIdx := -1
	if ins.HasBuffer() {
		bufIdx = cabIdx[ins.BufferID]
	}

	for head := 0; head < len(queue); head++ {
		g := queue[head]
		// 已发现目标后，比目标层更深的分组无需再处理。
		if goalDepth >= 0 && g.state.T > goalDepth {
			break
		}
		for _, lab := range g.labels {
			if nodes >= nodeCap {
				return &Outcome{
					Verdict:    VerdictCapExceeded,
					LowerBound: lowerBound(ins, init.CabOf),
					Evidence: &Evidence{
						Kind: "search-cap", RejectHistogram: hist,
						ReachableStates: len(visited), MaxDepth: maxDepth,
						StateSetHash: hashStateKeys(stateKeys), NodeCap: nodeCap,
						Horizon: horizon,
						Note:    "搜索节点触顶，证据不完整，不能据此断言不可达",
					},
				}
			}

			// 目标判定只看布局；首次命中记录最短深度，同层标签全部收集用于择优。
			if equalCab(g.state.CabOf, goalCab) {
				if goalDepth < 0 {
					goalDepth = g.state.T
				}
				if g.state.T == goalDepth {
					goalLabels = append(goalLabels, lab)
				}
				continue
			}
			if goalDepth >= 0 {
				continue // 已找到目标层，非目标分支不再扩展
			}

			t := g.state.T
			// 越过视界：时变约束早已静止，再深只可能是可删除的循环。
			if t >= horizon {
				hist[RejectHorizon]++
				continue
			}
			for _, bid := range ins.SortedBoxIDs() {
				bi := boxIdx[bid]
				fromCi := g.state.CabOf[bi]
				if ins.Boxes[bi].Sealed {
					hist[RejectSealed]++
					continue
				}
				originZone := ZoneOf(ins, bi)
				for toCi := range ins.Cabinets {
					if toCi == fromCi {
						continue
					}
					// 分区边界。
					if ins.Cabinets[toCi].Zone != originZone {
						hist[RejectZone]++
						continue
					}
					// 回执：取(t)与放(t+1)两端都须有效；同类回执可互换，
					// 每个可用类别只产生一个后继（取该类剩余中编号最小者）。
					classOpts := usableClassOptions(classes, lab.rem, t, t+1)
					if len(classes) > 0 && len(classOpts) == 0 {
						hist[RejectNoPermit]++
						continue
					}
					if len(classes) == 0 {
						classOpts = []int{-1} // 工单不限制回执
					}
					for _, c := range classOpts {
						next := g.state.Clone()
						next.T = t + 1
						next.CabOf[bi] = toCi
						nl := &label{peak: max(lab.peak, bufferOccupancyAt(ins, next.CabOf, bufIdx))}
						var pid string
						if c >= 0 {
							nl.rem = append([]int(nil), lab.rem...)
							pc := classes[c]
							// 已消耗该类前 (len-rem) 条，最小剩余即下标 len-rem。
							pid = pc.IDs[len(pc.IDs)-nl.rem[c]]
							nl.rem[c]--
						}

						if vs := CheckLayoutAt(ins, next.T, next.CabOf); len(vs) > 0 {
							hist[dominantReject(vs)]++
							continue
						}

						nl.parent = lab
						nl.move = &Move{
							Step: next.T, BoxID: bid,
							FromCab: ins.Cabinets[fromCi].ID, ToCab: ins.Cabinets[toCi].ID,
							PermitID: pid, Phase: ins.Phases[ins.PhaseAt(next.T)].Name,
						}
						nodes++
						key := stateKey(ins, next.CabOf, next.T, nl.rem)
						grp, ok := visited[key]
						if !ok {
							grp = &group{state: next}
							visited[key] = grp
							queue = append(queue, grp)
							stateKeys = append(stateKeys, key)
						}
						if next.T > maxDepth {
							maxDepth = next.T
						}
						insertLabel(grp, nl)
					}
				}
			}
		}
	}

	if len(goalLabels) == 0 {
		return &Outcome{
			Verdict:    VerdictNoMigration,
			LowerBound: lowerBound(ins, init.CabOf),
			Evidence: &Evidence{
				Kind: "exhausted-no-migration", RejectHistogram: hist,
				ReachableStates: len(visited), MaxDepth: maxDepth,
				StateSetHash: hashStateKeys(stateKeys), Horizon: horizon,
				Note: "已穷尽整个可达状态空间（含有限视界内全部时变阶段）：最终布局合法，但无任何逐步隔离的迁移到达它",
			},
		}
	}

	best := goalLabels[0]
	for _, lab := range goalLabels[1:] {
		if betterGoalLabel(lab, best) {
			best = lab
		}
	}
	plan := reconstruct(ins, best)
	return &Outcome{Verdict: VerdictReachable, Plan: plan, LowerBound: lowerBound(ins, init.CabOf)}
}

// insertLabel 做安全剪枝。回执类别计数与暂存峰值只影响可行性、不进入
// 择优目标，因此资源不同的标签一律保留；仅当资源（峰值+各类别剩余数）
// 完全持平时按路径字典序去重，避免组合爆炸又不丢更优字典序。
func insertLabel(grp *group, nl *label) {
	for _, old := range grp.labels {
		if remEqual(old.rem, nl.rem) && old.peak == nl.peak {
			// 同一资源状态：BFS 按有序边扩展，先到的路径字典序不更大。
			if pathLE(old, nl) {
				return
			}
		}
	}
	grp.labels = append(grp.labels, nl)
}

func remEqual(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// usableClassOptions 返回在取/放两端均有效、且仍有剩余的回执类别下标。
func usableClassOptions(classes []permitClass, rem []int, tPick, tPlace int) []int {
	var out []int
	for c, pc := range classes {
		if rem[c] > 0 && usableWindow(pc, tPick) && usableWindow(pc, tPlace) {
			out = append(out, c)
		}
	}
	return out
}

func usableWindow(pc permitClass, t int) bool {
	if t < pc.From {
		return false
	}
	if pc.Until >= 0 && t > pc.Until {
		return false
	}
	return true
}

// pathLE 比较两条路径的字典序（逐搬动：盒号自然序，再目的柜自然序）。
func pathLE(a, b *label) bool {
	pa := movesOf(a)
	pb := movesOf(b)
	n := len(pa)
	if len(pb) < n {
		n = len(pb)
	}
	for i := 0; i < n; i++ {
		if c := compareMove(pa[i], pb[i]); c != 0 {
			return c < 0
		}
	}
	return len(pa) <= len(pb)
}

func compareMove(x, y *Move) int {
	if model.NaturalLess(x.BoxID, y.BoxID) {
		return -1
	}
	if model.NaturalLess(y.BoxID, x.BoxID) {
		return 1
	}
	if model.NaturalLess(x.ToCab, y.ToCab) {
		return -1
	}
	if model.NaturalLess(y.ToCab, x.ToCab) {
		return 1
	}
	// 盒与目的柜都相同时，优先消耗自然序最小的回执（确定性决胜）。
	if model.NaturalLess(x.PermitID, y.PermitID) {
		return -1
	}
	if model.NaturalLess(y.PermitID, x.PermitID) {
		return 1
	}
	return 0
}

func movesOf(l *label) []*Move {
	var rev []*Move
	for cur := l; cur != nil && cur.move != nil; cur = cur.parent {
		rev = append(rev, cur.move)
	}
	out := make([]*Move, len(rev))
	for i, m := range rev {
		out[len(rev)-1-i] = m
	}
	return out
}

func betterGoalLabel(a, b *label) bool {
	// 同深度（BFS 同层）下：暂存峰值优先，其次路径字典序。
	if a.peak != b.peak {
		return a.peak < b.peak
	}
	return pathLE(a, b)
}

func reconstruct(ins *model.Instance, l *label) *Plan {
	var rev []Move
	used := map[string]bool{}
	for cur := l; cur != nil && cur.move != nil; cur = cur.parent {
		rev = append(rev, *cur.move)
		if cur.move.PermitID != "" {
			used[cur.move.PermitID] = true
		}
	}
	moves := make([]Move, len(rev))
	for i, m := range rev {
		moves[len(rev)-1-i] = m
	}
	return &Plan{
		Moves: moves, MoveCount: len(moves),
		BufferPeak: l.peak, PermitsUsed: len(used),
	}
}

func equalCab(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func bufferOccupancy(ins *model.Instance, cabOf []int) int {
	if !ins.HasBuffer() {
		return 0
	}
	bufIdx := ins.CabinetIndex()[ins.BufferID]
	return bufferOccupancyAt(ins, cabOf, bufIdx)
}

func bufferOccupancyAt(_ *model.Instance, cabOf []int, bufIdx int) int {
	if bufIdx < 0 {
		return 0
	}
	n := 0
	for _, ci := range cabOf {
		if ci == bufIdx {
			n++
		}
	}
	return n
}

// settleTime 是最后一个时变约束生效的时刻：此后阶段、容量、冲突关系、
// 暂存窗口与所有回执有效期都不再变化，搜索进入静态问题。
func settleTime(ins *model.Instance) int {
	s := 0
	if len(ins.Phases) > 0 {
		if last := ins.Phases[len(ins.Phases)-1].StartAt; last > s {
			s = last
		}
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

// layoutResourceCount 是“布局 × 回执计数”组合数上界，用作静止期循环预算：
// 鸽巢原理保证超过该长度的静止期路径必然重复同一资源状态，可去环。
func layoutResourceCount(ins *model.Instance, classes []permitClass) int {
	layouts := 1
	for _, c := range ins.Cabinets {
		layouts *= c.Cap + 1 // 粗上界，宁可偏大也不漏解
	}
	permFactor := 1
	for _, pc := range classes {
		// 该类别剩余数量可取 0..len(pc.IDs)。
		permFactor *= len(pc.IDs) + 1
	}
	count := layouts * permFactor
	if count <= 0 { // 溢出保护
		return 1 << 20
	}
	return count
}

// lowerBound 是任何合法方案至少需要的搬动次数：初始布局与目标不同的盒数。
func lowerBound(ins *model.Instance, initCab []int) int {
	goal, missing := TargetAssignment(ins)
	if len(missing) > 0 {
		return -1
	}
	n := 0
	for i := range initCab {
		if initCab[i] != goal[i] {
			n++
		}
	}
	return n
}

// dominantReject 从一步失败的多条违规里选最主要原因（容量先于冲突先于窗口）。
func dominantReject(vs []Violation) string {
	priority := map[string]int{
		RejectCapacity: 0, RejectConflict: 1, RejectBufferWindow: 2, RejectZone: 3,
	}
	best := vs[0].Reason
	bestP := 99
	for _, v := range vs {
		if p, ok := priority[v.Reason]; ok && p < bestP {
			bestP, best = p, v.Reason
		}
	}
	return best
}

// stateKey 生成去重/哈希用的规范状态键：时刻、各盒柜位、各回执类别剩余数。
func stateKey(ins *model.Instance, cabOf []int, t int, rem []int) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "t=%d;", t)
	for _, bid := range ins.SortedBoxIDs() {
		bi := ins.BoxIndex()[bid]
		fmt.Fprintf(&sb, "%s=%s,", bid, ins.Cabinets[cabOf[bi]].ID)
	}
	if len(rem) > 0 {
		parts := make([]string, len(rem))
		for c, n := range rem {
			parts[c] = "c" + strconv.Itoa(c) + "=" + strconv.Itoa(n)
		}
		sb.WriteString("perm=" + strings.Join(parts, ","))
	}
	return sb.String()
}

func hashStateKeys(keys []string) string {
	sorted := append([]string(nil), keys...)
	sort.Strings(sorted)
	h := sha256.New()
	for _, k := range sorted {
		h.Write([]byte(k))
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))
}
