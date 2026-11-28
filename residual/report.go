package residual

import (
	"encoding/json"
	"fmt"
	"strings"
)

// CatalogReport 是一张合成映射图的完整只读复核报告。
type CatalogReport struct {
	CatalogName      string             `json:"catalog_name"`
	LogicalSize      int64              `json:"logical_size"`
	BlockSize        int64              `json:"block_size"`
	NowSeq           uint64             `json:"now_seq"`
	LiveSources      []Source           `json:"live_sources"`
	DroppedSnapshots int                `json:"dropped_snapshots"`
	ExpiredReaders   int                `json:"expired_readers"`
	ReadCounters     Counters           `json:"read_counters"`
	Directives       []DirectiveReport  `json:"directives"`
	Fanouts          []Fanout           `json:"fanouts"`
	NaiveChecks      []NaiveCheckResult `json:"naive_checks,omitempty"`
}

// NaiveCheckResult 是小图朴素验证的结论。
type NaiveCheckResult struct {
	Directive  string `json:"directive"`
	OK         bool   `json:"ok"`
	Mismatches int    `json:"mismatches"`
	Detail     string `json:"detail,omitempty"`
}

// BuildReport 对整张图跑复核并汇总。naive=true 时（仅小图）追加逐字节交叉验证。
func BuildReport(c *Catalog, naive bool) CatalogReport {
	e := NewEngine()
	sources, dropped, expired := liveSources(c)
	rep := CatalogReport{
		CatalogName: c.Name, LogicalSize: c.LogicalSize, BlockSize: c.BlockSize,
		NowSeq: c.NowSeq, LiveSources: sources,
		DroppedSnapshots: dropped, ExpiredReaders: expired,
	}
	for _, d := range c.Directives {
		rep.Directives = append(rep.Directives, e.Sweep(c, d))
		rep.Fanouts = append(rep.Fanouts, e.ComputeFanout(c, d))
	}
	rep.ReadCounters = e.Counters()
	if naive {
		for _, d := range c.Directives {
			mism, err := CrossCheck(c, d)
			res := NaiveCheckResult{Directive: d.ID, OK: err == nil && len(mism) == 0, Mismatches: len(mism)}
			if err != nil {
				res.Detail = err.Error()
			} else if len(mism) > 0 {
				res.Detail = mism[0].Detail
			}
			rep.NaiveChecks = append(rep.NaiveChecks, res)
		}
	}
	return rep
}

// JSON 渲染报告为缩进 JSON（只写调用者指定的目标，工具本身不碰盘符）。
func (r CatalogReport) JSON() ([]byte, error) {
	return json.MarshalIndent(r, "", "  ")
}

// Text 渲染人类可读的纯文本报告。
func (r CatalogReport) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "================ 合成块映射退役只读复核 ================\n")
	fmt.Fprintf(&b, "映射图: %s\n", r.CatalogName)
	fmt.Fprintf(&b, "逻辑空间: %#x (%d 字节)  块大小: %d  当前序列: %d\n",
		r.LogicalSize, r.LogicalSize, r.BlockSize, r.NowSeq)
	fmt.Fprintf(&b, "仍可读取副本来源(%d)，已删除快照 %d，超时读者 %d\n",
		len(r.LiveSources), r.DroppedSnapshots, r.ExpiredReaders)
	for _, s := range r.LiveSources {
		fmt.Fprintf(&b, "  - %-8s %-12s 代际=%-6s 分支=%-9s 保留=%s\n",
			s.Kind, s.ID, s.Generation, emptyDash(s.Branch), s.Retention)
	}
	fmt.Fprintf(&b, "读取计数: 表查询=%d extent扫描=%d 块校验=%d 字节读取=%d\n\n",
		r.ReadCounters.TableLookups, r.ReadCounters.ExtentScans,
		r.ReadCounters.BlockChecks, r.ReadCounters.ByteReads)

	for i, d := range r.Directives {
		fmt.Fprintf(&b, "-------- 擦除指令 %s  %s --------\n", d.Directive.ID, d.Directive.Range)
		if d.Directive.Comment != "" {
			fmt.Fprintf(&b, "说明: %s\n", d.Directive.Comment)
		}
		fmt.Fprintf(&b, "结论字节数: READABLE=%d  UNPROVEN=%d  ERASED=%d\n",
			d.ReadableBytes, d.UnprovenBytes, d.ErasedBytes)
		if d.EarliestResidual != nil {
			fmt.Fprintf(&b, "最早残留字节: %#x\n", *d.EarliestResidual)
		} else {
			fmt.Fprintf(&b, "最早残留字节: 无\n")
		}
		if d.ResidualSpan != nil {
			fmt.Fprintf(&b, "最小残留区间(并集): %s\n", fmtRanges(d.ResidualRanges))
			fmt.Fprintf(&b, "最小残留单区间包络: %s\n", d.ResidualSpan.String())
		} else {
			fmt.Fprintf(&b, "最小残留区间: 无（无 READABLE 残留）\n")
		}
		if len(d.ShortestChainGlobal) > 0 {
			fmt.Fprintf(&b, "最短反向引用链(%d 跳): %s\n", len(d.ShortestChainGlobal), fmtHops(d.ShortestChainGlobal))
		}
		for _, run := range d.Runs {
			fmt.Fprintf(&b, "  片段 %s  %-8s %d 字节\n", run.Range.String(), run.StatusS, run.Range.Len())
			for _, rc := range run.Replicas {
				val := rc.VisibleValue
				if val == "" {
					val = "-"
				}
				fmt.Fprintf(&b, "      %-8s %-12s -> %-8s %-22s 值=%s 链=%d跳\n",
					rc.Source.Kind, rc.Source.ID, rc.Status, rc.Reason, val, rc.ChainLength)
			}
		}
		if i < len(r.Fanouts) {
			f := r.Fanouts[i]
			fmt.Fprintf(&b, "  扇出: 触及底层块=%d 全量图块=%d 未触及=%d 跨度=%d字节 错位余量=%d字节\n",
				f.TouchedCount, f.FullMapBlocks, f.UntouchedBlocks, f.SpanBytes, f.SlackBytes)
			fmt.Fprintf(&b, "         触及块列表=%s\n", strings.Join(f.TouchedBlocks, ","))
		}
		b.WriteByte('\n')
	}
	if len(r.NaiveChecks) > 0 {
		fmt.Fprintf(&b, "-------- 小图朴素逐字节交叉验证 --------\n")
		for _, nc := range r.NaiveChecks {
			status := "PASS"
			if !nc.OK {
				status = "FAIL: " + nc.Detail
			}
			fmt.Fprintf(&b, "  %s: %s (不一致 %d 处)\n", nc.Directive, status, nc.Mismatches)
		}
	}
	return b.String()
}

func emptyDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func fmtRanges(rs []Range) string {
	parts := make([]string, len(rs))
	for i, r := range rs {
		parts[i] = r.String()
	}
	return strings.Join(parts, " ∪ ")
}

func fmtHops(hops []Hop) string {
	parts := make([]string, 0, len(hops))
	for _, h := range hops {
		if h.Note != "" {
			parts = append(parts, fmt.Sprintf("%s:%s(%s)", h.Kind, h.ID, h.Note))
		} else {
			parts = append(parts, fmt.Sprintf("%s:%s", h.Kind, h.ID))
		}
	}
	return strings.Join(parts, " -> ")
}
