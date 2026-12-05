// Package model 定义搬柜工单的离线数据模型。
//
// 建模约定（所有时间均为离散时钟 t=0,1,2,...，一次“取放”是原子移动，
// 在步骤 t 执行，完成后时钟推进到 t+1）：
//   - 盒是最小搬动单位，盒内材料整体搬动，不拆分。
//   - 封存盒位置固定，其占用仍计入所在柜的容量与冲突约束。
//   - 每个工单阶段可重定义分区容量与“禁止混放”的类别对；步骤 t 的
//     合法状态按当时有效阶段（startAt <= t 的最新阶段）判定，因此隔离
//     在每一步都被强制，而不是只校验最终布局。
//   - 暂存柜只在窗口内允许“占用”：步骤 t 结束时若暂存柜非空，t 必须
//     落在 [windowFrom, windowUntil]。
//   - 权限回执只在取放成功后消耗；带有效期的回执在“取”的时刻与“放”
//     的时刻都必须有效，可观测“在取放之间到期”。
package model

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// Cabinet 是一个柜位。Zone 非空时盒只能在同一分区内流动。
type Cabinet struct {
	ID     string
	Cap    int
	Zone   string
	Buffer bool // 是否为暂存柜
}

// Box 是一个整体搬动的材料盒。Sealed 为 true 时位置永远不可改变。
type Box struct {
	ID       string
	StartCab string
	Cat      string
	Sealed   bool
}

// Target 是单个盒的最终柜位要求。
type Target struct {
	BoxID string
	CabID string
}

// Phase 是工单阶段：自 StartAt 起生效，可重定义容量分区与类别冲突。
type Phase struct {
	Name      string
	StartAt   int
	Forbidden map[string]map[string]bool // 归一化为无序类别对
	// CapOverride 为 nil/缺项时回退到柜的基础容量。
	CapOverride map[string]int
}

// Permit 是一条权限回执。Until < 0 表示不会到期。
type Permit struct {
	ID    string
	From  int // 可用起始时刻（含）
	Until int // 可用截止时刻（含），负数表示长期有效
}

// UsableAt 判断回执在事件时刻 t 是否可用（取与放各自校验）。
func (p Permit) UsableAt(t int) bool {
	if t < p.From {
		return false
	}
	if p.Until >= 0 && t > p.Until {
		return false
	}
	return true
}

// Instance 是一份完整工单。
type Instance struct {
	Cabinets []Cabinet
	Boxes    []Box
	Targets  []Target
	Phases   []Phase
	BufferID string
	BufFrom  int
	BufUntil int
	Permits  []Permit
}

// ---------- 兼容元组与对象两种 JSON 写法的原始结构 ----------

type rawInstance struct {
	Cabinets     []rawCabinet      `json:"cabinets"`
	Boxes        []rawBox          `json:"boxes"`
	Targets      []rawTarget       `json:"target"`
	Phases       []rawPhase        `json:"phases"`
	BufferWindow []int             `json:"bufferWindow"`
	BufferID     string            `json:"bufferId"`
	PermitCount  *int              `json:"permitCount"`
	Permits      []json.RawMessage `json:"permits"`
}

type rawCabinet struct {
	ID     string
	Cap    int
	Zone   string
	Buffer bool
}

func (r *rawCabinet) UnmarshalJSON(b []byte) error {
	// 对象写法
	var obj struct {
		ID     string `json:"id"`
		Cap    int    `json:"cap"`
		Zone   string `json:"zone"`
		Buffer bool   `json:"buffer"`
	}
	if err := json.Unmarshal(b, &obj); err == nil && obj.ID != "" {
		*r = rawCabinet{ID: obj.ID, Cap: obj.Cap, Zone: obj.Zone, Buffer: obj.Buffer}
		return nil
	}
	// 元组写法：["a", 1] 或 ["stash", 2, {"zone":"z1","buffer":true}]
	var tup []json.RawMessage
	if err := json.Unmarshal(b, &tup); err != nil {
		return fmt.Errorf("cabinet 既不是对象也不是数组: %s", string(b))
	}
	if len(tup) < 2 {
		return fmt.Errorf("cabinet 元组至少需要 [id, cap]: %s", string(b))
	}
	if err := json.Unmarshal(tup[0], &r.ID); err != nil {
		return fmt.Errorf("cabinet id 不是字符串: %w", err)
	}
	if err := json.Unmarshal(tup[1], &r.Cap); err != nil {
		return fmt.Errorf("cabinet cap 不是整数: %w", err)
	}
	for _, extra := range tup[2:] {
		var o struct {
			Zone   string `json:"zone"`
			Buffer bool   `json:"buffer"`
		}
		if err := json.Unmarshal(extra, &o); err != nil {
			return fmt.Errorf("cabinet 选项无法解析: %w", err)
		}
		r.Zone = o.Zone
		r.Buffer = o.Buffer
	}
	return nil
}

type rawBox struct {
	ID       string
	StartCab string
	Cat      string
	Sealed   bool
}

func (r *rawBox) UnmarshalJSON(b []byte) error {
	var obj struct {
		ID     string `json:"id"`
		Cab    string `json:"cab"`
		Cat    string `json:"cat"`
		Sealed bool   `json:"sealed"`
	}
	if err := json.Unmarshal(b, &obj); err == nil && obj.ID != "" {
		*r = rawBox{ID: obj.ID, StartCab: obj.Cab, Cat: obj.Cat, Sealed: obj.Sealed}
		return nil
	}
	var tup []json.RawMessage
	if err := json.Unmarshal(b, &tup); err != nil {
		return fmt.Errorf("box 既不是对象也不是数组: %s", string(b))
	}
	if len(tup) < 3 {
		return fmt.Errorf("box 元组至少需要 [id, cab, cat]: %s", string(b))
	}
	if err := json.Unmarshal(tup[0], &r.ID); err != nil {
		return err
	}
	if err := json.Unmarshal(tup[1], &r.StartCab); err != nil {
		return err
	}
	if err := json.Unmarshal(tup[2], &r.Cat); err != nil {
		return err
	}
	for _, extra := range tup[3:] {
		var o struct {
			Sealed bool `json:"sealed"`
		}
		if err := json.Unmarshal(extra, &o); err == nil && o.Sealed {
			r.Sealed = true
		}
	}
	return nil
}

type rawTarget struct {
	BoxID string
	CabID string
}

func (r *rawTarget) UnmarshalJSON(b []byte) error {
	var obj struct {
		Box string `json:"box"`
		Cab string `json:"cab"`
	}
	if err := json.Unmarshal(b, &obj); err == nil && obj.Box != "" {
		r.BoxID, r.CabID = obj.Box, obj.Cab
		return nil
	}
	var tup []string
	if err := json.Unmarshal(b, &tup); err != nil {
		return fmt.Errorf("target 既不是对象也不是数组: %s", string(b))
	}
	if len(tup) != 2 {
		return fmt.Errorf("target 元组必须是 [box, cab]: %s", string(b))
	}
	r.BoxID, r.CabID = tup[0], tup[1]
	return nil
}

type rawPhase struct {
	Name      string         `json:"name"`
	StartAt   int            `json:"startAt"`
	Forbidden [][]string     `json:"forbidden"`
	Capacity  map[string]int `json:"capacity"`
}

type rawPermit struct {
	ID    string `json:"id"`
	From  int    `json:"from"`
	Until int    `json:"until"`
}

// Parse 解析并完整校验一份工单 JSON。
func Parse(data []byte) (*Instance, error) {
	// 兼容 Windows 工具（如 PowerShell 5.1 的 utf8）写出的 UTF-8 BOM。
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	var raw rawInstance
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("JSON 解析失败: %w", err)
	}
	ins := &Instance{}

	// 柜
	cabIndex := map[string]int{}
	if len(raw.Cabinets) == 0 {
		return nil, fmt.Errorf("工单至少需要一个柜")
	}
	for i, rc := range raw.Cabinets {
		if rc.ID == "" {
			return nil, fmt.Errorf("第 %d 个柜缺少 id", i)
		}
		if _, dup := cabIndex[rc.ID]; dup {
			return nil, fmt.Errorf("柜 id 重复: %s", rc.ID)
		}
		if rc.Cap <= 0 {
			return nil, fmt.Errorf("柜 %s 容量必须为正: %d", rc.ID, rc.Cap)
		}
		cabIndex[rc.ID] = i
		ins.Cabinets = append(ins.Cabinets, Cabinet{
			ID: rc.ID, Cap: rc.Cap, Zone: rc.Zone, Buffer: rc.Buffer,
		})
	}

	// 盒
	boxIndex := map[string]int{}
	if len(raw.Boxes) == 0 {
		return nil, fmt.Errorf("工单至少需要一个盒")
	}
	for i, rb := range raw.Boxes {
		if rb.ID == "" {
			return nil, fmt.Errorf("第 %d 个盒缺少 id", i)
		}
		if _, dup := boxIndex[rb.ID]; dup {
			return nil, fmt.Errorf("盒 id 重复: %s", rb.ID)
		}
		if _, ok := cabIndex[rb.StartCab]; !ok {
			return nil, fmt.Errorf("盒 %s 的初始柜 %s 不存在", rb.ID, rb.StartCab)
		}
		boxIndex[rb.ID] = i
		ins.Boxes = append(ins.Boxes, Box{
			ID: rb.ID, StartCab: rb.StartCab, Cat: rb.Cat, Sealed: rb.Sealed,
		})
	}

	// 目标
	if len(raw.Targets) == 0 {
		return nil, fmt.Errorf("工单至少需要一条 target")
	}
	for _, rt := range raw.Targets {
		if _, ok := boxIndex[rt.BoxID]; !ok {
			return nil, fmt.Errorf("target 引用了不存在的盒: %s", rt.BoxID)
		}
		if _, ok := cabIndex[rt.CabID]; !ok {
			return nil, fmt.Errorf("盒 %s 的目标柜 %s 不存在", rt.BoxID, rt.CabID)
		}
		ins.Targets = append(ins.Targets, Target{BoxID: rt.BoxID, CabID: rt.CabID})
	}

	// 暂存柜：优先识别显式 buffer 标记；元组写法的历史工单里柜名就叫
	// "buffer"，在没有显式标记时按 id 隐式识别。
	ins.BufferID = raw.BufferID
	for i := range ins.Cabinets {
		c := &ins.Cabinets[i]
		if c.Buffer {
			if ins.BufferID == "" {
				ins.BufferID = c.ID
			} else if ins.BufferID != c.ID {
				return nil, fmt.Errorf("存在多个暂存柜: %s 与 %s", ins.BufferID, c.ID)
			}
		}
	}
	if ins.BufferID == "" {
		for _, c := range ins.Cabinets {
			if c.ID == "buffer" {
				ins.BufferID = c.ID
				break
			}
		}
	}
	if ins.BufferID != "" {
		for i := range ins.Cabinets {
			if ins.Cabinets[i].ID == ins.BufferID {
				ins.Cabinets[i].Buffer = true
			}
		}
	}
	if len(raw.BufferWindow) != 0 {
		if len(raw.BufferWindow) != 2 {
			return nil, fmt.Errorf("bufferWindow 必须是 [from, until]")
		}
		ins.BufFrom, ins.BufUntil = raw.BufferWindow[0], raw.BufferWindow[1]
		if ins.BufFrom > ins.BufUntil {
			return nil, fmt.Errorf("bufferWindow 起点晚于终点")
		}
		if ins.BufferID == "" {
			return nil, fmt.Errorf("声明了 bufferWindow 但没有暂存柜")
		}
	}

	// 阶段
	if len(raw.Phases) == 0 {
		ins.Phases = []Phase{{Name: "phase-0", StartAt: 0}}
	} else {
		for i, rp := range raw.Phases {
			if rp.StartAt < 0 {
				return nil, fmt.Errorf("阶段 %s 的 startAt 不能为负", rp.Name)
			}
			if i > 0 && rp.StartAt < raw.Phases[i-1].StartAt {
				return nil, fmt.Errorf("阶段 startAt 必须单调不减")
			}
			for cid := range rp.Capacity {
				if _, ok := cabIndex[cid]; !ok {
					return nil, fmt.Errorf("阶段 %s 的容量覆盖引用了不存在的柜 %s", rp.Name, cid)
				}
			}
			fb := map[string]map[string]bool{}
			for _, pair := range rp.Forbidden {
				if len(pair) != 2 {
					return nil, fmt.Errorf("阶段 %s 的冲突类别对长度必须为 2", rp.Name)
				}
				a, b := pair[0], pair[1]
				if a == b {
					continue // 同类禁止混放没有意义，忽略
				}
				if NaturalLess(b, a) {
					a, b = b, a
				}
				if fb[a] == nil {
					fb[a] = map[string]bool{}
				}
				fb[a][b] = true
			}
			name := rp.Name
			if name == "" {
				name = fmt.Sprintf("phase-%d", i)
			}
			ins.Phases = append(ins.Phases, Phase{
				Name: name, StartAt: rp.StartAt, Forbidden: fb, CapOverride: rp.Capacity,
			})
		}
		if ins.Phases[0].StartAt != 0 {
			return nil, fmt.Errorf("首个阶段必须从 startAt=0 开始")
		}
	}

	// 回执：permits 优先；否则用 permitCount 生成无到期回执。
	if len(raw.Permits) > 0 {
		for i, rp := range raw.Permits {
			var p rawPermit
			if err := json.Unmarshal(rp, &p); err != nil {
				// 也允许纯字符串 id（无到期）
				var id string
				if err2 := json.Unmarshal(rp, &id); err2 != nil {
					return nil, fmt.Errorf("第 %d 条回执无法解析: %v", i, err)
				}
				p = rawPermit{ID: id, Until: -1}
			}
			if p.ID == "" {
				p.ID = fmt.Sprintf("permit-%d", i)
			}
			if p.Until >= 0 && p.From > p.Until {
				return nil, fmt.Errorf("回执 %s 的 from 晚于 until", p.ID)
			}
			ins.Permits = append(ins.Permits, Permit{ID: p.ID, From: p.From, Until: p.Until})
		}
	} else if raw.PermitCount != nil {
		if *raw.PermitCount < 0 {
			return nil, fmt.Errorf("permitCount 不能为负")
		}
		for i := 0; i < *raw.PermitCount; i++ {
			ins.Permits = append(ins.Permits, Permit{ID: fmt.Sprintf("permit-%d", i), Until: -1})
		}
	} else {
		// 不给回执即视为不限制数量。
		ins.Permits = nil
	}

	// 初始布局引用检查之外，封存盒目标必须与初始柜一致（封存=不可动）。
	targetCab := map[string]string{}
	for _, tg := range ins.Targets {
		targetCab[tg.BoxID] = tg.CabID
	}
	for _, b := range ins.Boxes {
		if b.Sealed {
			if want, ok := targetCab[b.ID]; ok && want != b.StartCab {
				return nil, fmt.Errorf("封存盒 %s 不可移动，但目标柜为 %s（初始柜 %s）", b.ID, want, b.StartCab)
			}
		}
	}
	return ins, nil
}

// ---------- 索引辅助 ----------

// CabinetIndex 返回柜 id -> 下标。
func (in *Instance) CabinetIndex() map[string]int {
	m := make(map[string]int, len(in.Cabinets))
	for i, c := range in.Cabinets {
		m[c.ID] = i
	}
	return m
}

// BoxIndex 返回盒 id -> 下标（盒按 ID 自然序排列后的稳定顺序）。
func (in *Instance) BoxIndex() map[string]int {
	m := make(map[string]int, len(in.Boxes))
	for i, b := range in.Boxes {
		m[b.ID] = i
	}
	return m
}

// PhaseAt 返回时刻 t 有效阶段的下标。
func (in *Instance) PhaseAt(t int) int {
	idx := 0
	for i, p := range in.Phases {
		if p.StartAt <= t {
			idx = i
		} else {
			break
		}
	}
	return idx
}

// CapacityAt 返回柜 cabID 在阶段 phaseIdx 下的有效容量。
func (in *Instance) CapacityAt(cabID string, phaseIdx int) int {
	p := in.Phases[phaseIdx]
	if p.CapOverride != nil {
		if v, ok := p.CapOverride[cabID]; ok {
			return v
		}
	}
	for _, c := range in.Cabinets {
		if c.ID == cabID {
			return c.Cap
		}
	}
	return 0
}

// ConflictAt 判断两个类别在阶段 phaseIdx 下是否禁止混放。
func (in *Instance) ConflictAt(a, b string, phaseIdx int) bool {
	if a == b {
		return false
	}
	fb := in.Phases[phaseIdx].Forbidden
	x, y := a, b
	if NaturalLess(y, x) {
		x, y = y, x
	}
	return fb[x][y]
}

// HasBuffer 报告工单是否声明了暂存柜。
func (in *Instance) HasBuffer() bool { return in.BufferID != "" }

// TargetMap 返回盒 id -> 目标柜。
func (in *Instance) TargetMap() map[string]string {
	m := make(map[string]string, len(in.Targets))
	for _, t := range in.Targets {
		m[t.BoxID] = t.CabID
	}
	return m
}

// NaturalLess 是“盒号顺序”的自然序：按数字段数值比较，
// 例如 b2 < b10；非数字段退化为字典序。
func NaturalLess(a, b string) bool {
	ta, tb := tokenize(a), tokenize(b)
	n := len(ta)
	if len(tb) < n {
		n = len(tb)
	}
	for i := 0; i < n; i++ {
		x, y := ta[i], tb[i]
		xNum, xErr := strconv.Atoi(x)
		yNum, yErr := strconv.Atoi(y)
		xIsNum, yIsNum := xErr == nil, yErr == nil
		switch {
		case xIsNum && yIsNum:
			if xNum != yNum {
				return xNum < yNum
			}
		case xIsNum != yIsNum:
			return xIsNum // 数字段排在非数字段前
		default:
			if x != y {
				return x < y
			}
		}
	}
	return len(ta) < len(tb)
}

func tokenize(s string) []string {
	var toks []string
	var sb strings.Builder
	isDigit := func(c byte) bool { return c >= '0' && c <= '9' }
	flush := func() {
		if sb.Len() > 0 {
			toks = append(toks, sb.String())
			sb.Reset()
		}
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if i == 0 || isDigit(c) != isDigit(s[i-1]) {
			flush()
		}
		sb.WriteByte(c)
	}
	flush()
	return toks
}

// SortedBoxIDs 返回按自然序排列的盒 id（确定性输出用）。
func (in *Instance) SortedBoxIDs() []string {
	ids := make([]string, len(in.Boxes))
	for i, b := range in.Boxes {
		ids[i] = b.ID
	}
	sort.Slice(ids, func(i, j int) bool { return NaturalLess(ids[i], ids[j]) })
	return ids
}
