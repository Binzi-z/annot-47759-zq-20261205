// accept 是离线搬柜验收命令行工具（仅依赖 Go 标准库）。
//
// 用法：
//
//	accept -file task.json                # 验收单个工单，输出人类可读报告
//	accept -file task.json -json          # 输出机器可读 JSON
//	accept -stdin -json                   # 从标准输入读工单
//	accept -recheck before.json after.json -json
//	                                      # 增量重查：after 相比 before 增加约束后
//	                                      # 实际需要重算的迁移分量
//	accept -cap 1000000                   # 调整搜索节点上限
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"

	"example.invalid/annot-47759/internal/engine"
	"example.invalid/annot-47759/internal/model"
	"example.invalid/annot-47759/internal/oracle"
	"example.invalid/annot-47759/internal/recheck"
)

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "accept:", err)
		os.Exit(2)
	}
}

func run(args []string, stdin io.Reader, stdout io.Writer) error {
	fs := flag.NewFlagSet("accept", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	file := fs.String("file", "", "工单 JSON 路径")
	useStdin := fs.Bool("stdin", false, "从标准输入读取工单")
	asJSON := fs.Bool("json", false, "输出 JSON")
	cap := fs.Int("cap", engine.DefaultNodeCap, "搜索节点上限")
	recheckAfter := fs.String("recheck", "", "增量重查：基线工单路径，配合 -file 作为变更后工单")
	if err := fs.Parse(args); err != nil {
		return err
	}

	switch {
	case *recheckAfter != "":
		if *file == "" {
			return fmt.Errorf("增量重查需要 -file 指定变更后工单，-recheck 指定基线工单")
		}
		before, err := loadFile(*recheckAfter)
		if err != nil {
			return err
		}
		after, err := loadFile(*file)
		if err != nil {
			return err
		}
		rep := recheck.Recheck(before, after, *cap)
		if *asJSON {
			return writeJSON(stdout, rep)
		}
		printRecheck(stdout, rep)
		return nil
	default:
		ins, err := loadInput(*file, *useStdin, stdin)
		if err != nil {
			return err
		}
		out := engine.Solve(ins, *cap)
		// 可完整枚举的小柜工单，自动用独立 oracle 交叉核对。
		if !*asJSON {
			crossCheck(stdout, ins, out)
		}
		if *asJSON {
			return writeJSON(stdout, out)
		}
		printOutcome(stdout, ins, out)
		return nil
	}
}

func loadInput(path string, useStdin bool, stdin io.Reader) (*model.Instance, error) {
	if useStdin {
		data, err := io.ReadAll(stdin)
		if err != nil {
			return nil, err
		}
		return model.Parse(data)
	}
	if path == "" {
		return nil, fmt.Errorf("需要 -file 或 -stdin 指定工单")
	}
	return loadFile(path)
}

func loadFile(path string) (*model.Instance, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取 %s 失败: %w", path, err)
	}
	return model.Parse(data)
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func crossCheck(w io.Writer, ins *model.Instance, out *engine.Outcome) {
	// 仅对规模足够小的工单跑全枚举，避免指数爆炸影响正常验收。
	if len(ins.Boxes) > 8 || len(ins.Cabinets) > 6 {
		return
	}
	enum := oracle.Enumerate(ins, 200_000)
	fmt.Fprintf(w, "oracle 交叉核对: 可达=%v 最短=%d 枚举状态=%d 截断=%v\n",
		enum.Reachable, enum.MinMoves, enum.ReachableStates, enum.Truncated)
	if out.Verdict == engine.VerdictReachable && out.Plan != nil {
		var replayMoves []struct {
			BoxID   string
			FromCab string
			ToCab   string
			Permit  string
		}
		for _, mv := range out.Plan.Moves {
			replayMoves = append(replayMoves, struct {
				BoxID, FromCab, ToCab, Permit string
			}{mv.BoxID, mv.FromCab, mv.ToCab, mv.PermitID})
		}
		if err := oracle.Replay(ins, replayMoves); err != nil {
			fmt.Fprintf(w, "oracle 重放失败: step=%d %s %s\n", err.Step, err.Reason, err.Detail)
		} else {
			fmt.Fprintln(w, "oracle 重放: 序列逐步合法且到达目标")
		}
	}
}

func printOutcome(w io.Writer, ins *model.Instance, out *engine.Outcome) {
	fmt.Fprintf(w, "结论: %s\n", out.Verdict)
	fmt.Fprintf(w, "搬动次数下界: %d\n", out.LowerBound)
	switch out.Verdict {
	case engine.VerdictReachable:
		p := out.Plan
		fmt.Fprintf(w, "搬动次数: %d  暂存峰值: %d  回执消耗: %d\n",
			p.MoveCount, p.BufferPeak, p.PermitsUsed)
		for _, mv := range p.Moves {
			permit := mv.PermitID
			if permit == "" {
				permit = "-"
			}
			fmt.Fprintf(w, "  t=%d 盒 %-6s %-6s -> %-6s 回执=%-8s 阶段=%s\n",
				mv.Step, mv.BoxID, mv.FromCab, mv.ToCab, permit, mv.Phase)
		}
	case engine.VerdictBadLayout:
		fmt.Fprintln(w, "不可达类型: 最终无合法布局")
		printEvidence(w, out.Evidence)
	case engine.VerdictNoMigration:
		fmt.Fprintln(w, "不可达类型: 布局合法但无合法迁移（已穷尽可达状态空间）")
		printEvidence(w, out.Evidence)
	case engine.VerdictBadInput:
		fmt.Fprintln(w, "不可达类型: 工单/初始布局非法")
		printEvidence(w, out.Evidence)
	case engine.VerdictCapExceeded:
		fmt.Fprintln(w, "警告: 搜索触顶，以下证据不完整，不能断言不可达")
		printEvidence(w, out.Evidence)
	}
}

func printEvidence(w io.Writer, e *engine.Evidence) {
	if e == nil {
		return
	}
	fmt.Fprintf(w, "证据 kind=%s\n", e.Kind)
	if e.ReachableStates > 0 || e.StateSetHash != "" {
		fmt.Fprintf(w, "  可达状态数=%d 最大深度=%d 有限视界=%d\n", e.ReachableStates, e.MaxDepth, e.Horizon)
		fmt.Fprintf(w, "  可达状态集合 SHA-256=%s\n", e.StateSetHash)
	}
	if len(e.RejectHistogram) > 0 {
		fmt.Fprintln(w, "  拒绝原因直方图:")
		keys := make([]string, 0, len(e.RejectHistogram))
		for k := range e.RejectHistogram {
			keys = append(keys, k)
		}
		sortStrings(keys)
		for _, k := range keys {
			fmt.Fprintf(w, "    %-20s %d\n", k, e.RejectHistogram[k])
		}
	}
	for _, v := range e.Violations {
		fmt.Fprintf(w, "  - [%s] %s\n", v.Reason, v.Detail)
	}
	if e.Note != "" {
		fmt.Fprintln(w, "  说明:", e.Note)
	}
}

func printRecheck(w io.Writer, r recheck.Report) {
	fmt.Fprintf(w, "分量总数=%d 重查=%d 复用=%d 全量退回=%v\n",
		r.Components, r.RecheckedComponents, r.ReusedComponents, r.FullFallback)
	fmt.Fprintf(w, "实际重算迁移分量占比=%.4f（盒数 %d/%d）\n",
		r.RecomputedMigrationFraction, r.RecheckedBoxes, r.TotalBoxes)
	if r.Reason != "" {
		fmt.Fprintln(w, "退回原因:", r.Reason)
	}
	for _, c := range r.PerComponent {
		mark := "复用"
		if !c.Reused {
			mark = "重查"
		}
		fmt.Fprintf(w, "  分区 %-10s 盒=%2d %s 指纹=%s", c.Zone, c.Boxes, mark, short(c.Fingerprint))
		if c.Verdict != "" {
			fmt.Fprintf(w, " 结论=%s 搬动=%d", c.Verdict, c.MoveCount)
		}
		fmt.Fprintln(w)
	}
}

func short(s string) string {
	if len(s) <= 12 {
		return s
	}
	return s[:12] + "..."
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j-1] > s[j]; j-- {
			s[j-1], s[j] = s[j], s[j-1]
		}
	}
}
