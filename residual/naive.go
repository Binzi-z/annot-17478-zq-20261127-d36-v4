package residual

import "fmt"

// ByteCell 是朴素参考表中单个逻辑字节的核对结果（仅用于小图）。
type ByteCell struct {
	Offset   int64
	Verdict  Verdict
	Value    byte
	HasValue bool
	// PerSource 保留每个来源的独立结论，确保部分写不会把整块判没。
	PerSource map[string]SourceVerdict
}

// SourceVerdict 是单个来源在单个字节上的解析。
type SourceVerdict struct {
	Source  Source
	Verdict Verdict
	Value   byte
	HasVal  bool
	Hops    []Hop
}

// NaiveReferenceTable 用最朴素的逐字节方式建立参考表：
// 对区间内每一个字节、每一个仍可读取的来源各解析一次。
// 只允许在小图上调用；大图请用 Engine.Sweep 的事件点切分。
func NaiveReferenceTable(c *Catalog, r Range) []ByteCell {
	e := NewEngine()
	sources, _, _ := liveSources(c)
	out := make([]ByteCell, 0, r.Len())
	for off := r.Start; off < r.End; off++ {
		cell := ByteCell{Offset: off, Verdict: StatusNoMapping, PerSource: map[string]SourceVerdict{}}
		for _, src := range sources {
			v, val, hops := e.ReadLogicalByte(c, src, off)
			cell.PerSource[src.Kind+":"+src.ID] = SourceVerdict{
				Source: src, Verdict: v, Value: val, HasVal: v == StatusReadable, Hops: hops,
			}
			cell.Verdict = mergeVerdict(cell.Verdict, v)
			if v == StatusReadable && !cell.HasValue {
				cell.HasValue = true
				cell.Value = val
			}
		}
		out = append(out, cell)
	}
	return out
}

// NaiveMismatch 是一处朴素表与区间引擎结果不一致的细节。
type NaiveMismatch struct {
	Offset int64
	Naive  Verdict
	Engine Verdict
	Detail string
}

// CrossCheck 用朴素逐字节表交叉验证 Engine.Sweep 的合并结论。
// 返回 nil 表示两种独立实现对每个字节的三态判定完全一致。
func CrossCheck(c *Catalog, d EraseDirective) ([]NaiveMismatch, error) {
	table := NaiveReferenceTable(c, d.Range)
	e := NewEngine()
	rep := e.Sweep(c, d)
	runAt := func(off int64) (Verdict, bool) {
		for _, r := range rep.Runs {
			if r.Range.Contains(off) {
				return r.Status, true
			}
		}
		return 0, false
	}
	var mism []NaiveMismatch
	for _, cell := range table {
		got, ok := runAt(cell.Offset)
		if !ok {
			return nil, fmt.Errorf("engine produced no run covering %#x", cell.Offset)
		}
		if got != cell.Verdict {
			mism = append(mism, NaiveMismatch{
				Offset: cell.Offset, Naive: cell.Verdict, Engine: got,
				Detail: fmt.Sprintf("naive=%s engine=%s", cell.Verdict, got),
			})
		}
	}
	// 反向校验：引擎统计的字节数必须与朴素表逐字节计数一致。
	var nRead, nUnp, nEra int64
	for _, cell := range table {
		switch cell.Verdict {
		case StatusReadable:
			nRead++
		case StatusUnproven:
			nUnp++
		default:
			nEra++
		}
	}
	if nRead != rep.ReadableBytes || nUnp != rep.UnprovenBytes || nEra != rep.ErasedBytes {
		mism = append(mism, NaiveMismatch{
			Naive:  StatusReadable,
			Engine: StatusNoMapping,
			Detail: fmt.Sprintf("byte counts differ naive(r=%d u=%d e=%d) engine(r=%d u=%d e=%d)",
				nRead, nUnp, nEra, rep.ReadableBytes, rep.UnprovenBytes, rep.ErasedBytes),
		})
	}
	return mism, nil
}
