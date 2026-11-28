package residual

import (
	"fmt"
	"sort"
)

// Counters 记录一次复核中的“读取”次数，用于证明大图没有逐字节遍历
// 整个逻辑地址空间：计数器只随实际访问的 extent/表/块增长，
// 与 LogicalSize 无关（同一张图把空闲逻辑空间扩大，计数保持不变）。
type Counters struct {
	TableLookups int `json:"table_lookups"`
	ExtentScans  int `json:"extent_scans"`
	BlockChecks  int `json:"block_checks"`
	ByteReads    int `json:"byte_reads"`
}

// Engine 是无状态的只读解析器（计数器除外）。
type Engine struct {
	counters Counters
}

// NewEngine 创建只读解析器并清零计数器。
func NewEngine() *Engine { return &Engine{} }

// Counters 返回当前读取计数。
func (e *Engine) Counters() Counters { return e.counters }

// Source 标识一个“仍可读取的副本”的来源。
type Source struct {
	Kind       string `json:"kind"` // active | snapshot | reader
	ID         string `json:"id"`
	Generation string `json:"generation"`
	Branch     string `json:"branch"`
	// Retention 描述保留状态：retained / expired-dropped / pinned-reader / active-pointer
	Retention string `json:"retention"`
}

// Hop 是反向引用链上的一跳。
type Hop struct {
	Kind string `json:"kind"` // index | table | extent | block
	ID   string `json:"id"`
	Note string `json:"note,omitempty"`
}

// Resolution 是某个来源在某个逻辑偏移上的解析结果。
type Resolution struct {
	Status  Verdict
	Reason  Reason
	Extent  *Extent
	BlockID string
	Hops    []Hop
}

// liveSources 落实保留时间与读者生命周期：
//   - 活跃指针始终是一个来源；
//   - 保留期内（Retained 且未 Dropped）的快照（含发散分支）都要纳入；
//   - 已过保留期且删除的快照不再可读，仅在报告中留审计计数；
//   - 只有 Active 的旧读者仍固定着映射，超时退出的读者排除。
func liveSources(c *Catalog) ([]Source, int, int) {
	out := make([]Source, 0, len(c.Snapshots)+len(c.Readers)+1)
	droppedSnaps, expiredReaders := 0, 0
	out = append(out, Source{
		Kind: "active", ID: "active-pointer", Generation: c.ActiveGeneration,
		Retention: "active-pointer",
	})
	for _, s := range c.Snapshots {
		if s.Dropped || !s.Retained {
			droppedSnaps++
			continue
		}
		out = append(out, Source{
			Kind: "snapshot", ID: s.ID, Generation: s.Generation,
			Branch: s.Branch, Retention: fmt.Sprintf("retained(expires seq %d)", s.Expires),
		})
	}
	for _, r := range c.Readers {
		if !r.Active {
			expiredReaders++
			continue
		}
		out = append(out, Source{
			Kind: "reader", ID: r.ID, Generation: r.Generation,
			Retention: "pinned-reader",
		})
	}
	return out, droppedSnaps, expiredReaders
}

// resolveGeneration 在单个索引代际内解析一个逻辑偏移。
// 解析顺序：先查本代直接 extent，再按表引用逐层下钻；
// 任何覆盖该偏移的下层表遗失，立即给出 UNPROVEN。
func (e *Engine) resolveGeneration(c *Catalog, genID string, off int64) Resolution {
	gen, ok := c.Generations[genID]
	if !ok {
		return Resolution{Status: StatusUnproven, Reason: ReasonNoGeneration,
			Hops: []Hop{{Kind: "index", ID: genID, Note: "generation missing"}}}
	}
	hops := []Hop{{Kind: "index", ID: gen.ID}}

	// 1) 直接登记的 extent（最后一条命中的 overlay 生效，模拟写时复制覆盖）。
	var direct *Extent
	for i := range gen.Direct {
		e.counters.ExtentScans++
		if gen.Direct[i].Log.Contains(off) {
			ex := gen.Direct[i]
			direct = &ex
		}
	}
	if direct != nil {
		h := append(append([]Hop{}, hops...), Hop{Kind: "extent", ID: fmt.Sprintf("%s->%s", direct.Log.String(), direct.BlockID)})
		return e.checkBlock(c, direct, h)
	}

	// 2) 下层表引用。
	for _, ref := range gen.Tables {
		if !ref.Cover.Contains(off) {
			continue
		}
		e.counters.TableLookups++
		tbl, ok := c.Tables[ref.TableID]
		h := append(append([]Hop{}, hops...), Hop{Kind: "table", ID: ref.TableID})
		if !ok || tbl == nil || !tbl.Present {
			id := ref.TableID
			if tbl != nil {
				id = tbl.ID
			}
			return Resolution{Status: StatusUnproven, Reason: ReasonMissingTable,
				Hops: append(h, Hop{Kind: "table", ID: id, Note: "lower table lost"})}
		}
		var hit *Extent
		for i := range tbl.Extents {
			e.counters.ExtentScans++
			if tbl.Extents[i].Log.Contains(off) {
				ex := tbl.Extents[i]
				hit = &ex
			}
		}
		if hit == nil {
			// 表存在且覆盖该区间，但区间内没有任何 extent —— 这是被证实的空洞。
			return Resolution{Status: StatusNoMapping, Reason: ReasonHole, Hops: h}
		}
		h = append(h, Hop{Kind: "extent", ID: fmt.Sprintf("%s->%s", hit.Log.String(), hit.BlockID)})
		return e.checkBlock(c, hit, h)
	}

	// 3) 没有任何直接 extent 或表覆盖 —— 完整证据下的逻辑空洞。
	return Resolution{Status: StatusNoMapping, Reason: ReasonHole, Hops: hops}
}

// checkBlock 校验 extent 指向的物理块是否真的能读出指定字节。
// 关键保守原则：块被释放、去重引用失效、压缩覆盖不足、extent 越界，
// 一律是 UNPROVEN 而不是“整块不存在”。
func (e *Engine) checkBlock(c *Catalog, ex *Extent, hops []Hop) Resolution {
	e.counters.BlockChecks++
	blk, ok := c.Blocks[ex.BlockID]
	if !ok || blk == nil {
		return Resolution{Status: StatusUnproven, Reason: ReasonBlockFreed, Extent: ex,
			BlockID: ex.BlockID, Hops: append(hops, Hop{Kind: "block", ID: ex.BlockID, Note: "dangling reference"})}
	}
	hops = append(hops, Hop{Kind: "block", ID: blk.ID})
	if !blk.Present {
		return Resolution{Status: StatusUnproven, Reason: ReasonBlockFreed, Extent: ex,
			BlockID: blk.ID, Hops: append(hops, Hop{Kind: "block", ID: blk.ID, Note: "block freed"})}
	}
	if blk.RefCount <= 0 {
		return Resolution{Status: StatusUnproven, Reason: ReasonRefInvalid, Extent: ex,
			BlockID: blk.ID, Hops: append(hops, Hop{Kind: "block", ID: blk.ID, Note: "dedup refcount zero"})}
	}
	physEnd := ex.PhysOff + ex.Log.Len()
	if physEnd > blk.Length() || ex.PhysOff < 0 {
		return Resolution{Status: StatusUnproven, Reason: ReasonExtentOverflow, Extent: ex,
			BlockID: blk.ID, Hops: append(hops, Hop{Kind: "block", ID: blk.ID, Note: "extent exceeds block"})}
	}
	if blk.Compressed != nil {
		ci := blk.Compressed
		if ci.InflatedLength <= 0 || ci.InflatedLength < physEnd {
			return Resolution{Status: StatusUnproven, Reason: ReasonCompressionGap, Extent: ex,
				BlockID: blk.ID, Hops: append(hops, Hop{Kind: "block", ID: blk.ID,
					Note: fmt.Sprintf("inflated %d < needed %d", ci.InflatedLength, physEnd)})}
		}
	}
	return Resolution{Status: StatusReadable, Reason: ReasonDirectExtent, Extent: ex,
		BlockID: blk.ID, Hops: hops}
}

// blockByte 读取合成块在块内偏移处的字节；稀疏块用确定性公式，不占内存。
func (e *Engine) blockByte(c *Catalog, blockID string, physOff int64) (byte, bool) {
	blk, ok := c.Blocks[blockID]
	if !ok || !blk.Present || physOff < 0 || physOff >= blk.Length() {
		return 0, false
	}
	e.counters.ByteReads++
	if blk.Sparse {
		// 确定性合成值：块号哈希与偏移混合，整个逻辑地址空间无需实字节数组。
		return byte(uint64(hashString(blockID)) ^ uint64(physOff)*0x9E3779B1), true
	}
	return blk.Data[physOff], true
}

// ReadLogicalByte 经某个来源解析并读取一个逻辑字节，返回三态与实际可见值。
// 供小图朴素逐字节参考表使用；大图扫描不调用本函数逐字节遍历。
func (e *Engine) ReadLogicalByte(c *Catalog, src Source, off int64) (Verdict, byte, []Hop) {
	res := e.resolveGeneration(c, src.Generation, off)
	if res.Status != StatusReadable {
		return res.Status, 0, res.Hops
	}
	phys, _ := res.Extent.Translate(off)
	v, ok := e.blockByte(c, res.BlockID, phys)
	if !ok {
		return StatusUnproven, 0, res.Hops
	}
	return StatusReadable, v, res.Hops
}

// previewValue 取片段首字节做“既有快照可见值”样本（每个片段只读一次），
// 复用 Sweep 已得到的解析结果，不重复查表。
func (e *Engine) previewValue(c *Catalog, src Source, r Range, res Resolution) (string, bool) {
	if res.Extent == nil {
		return "", false
	}
	phys, _ := res.Extent.Translate(r.Start)
	v, ok := e.blockByte(c, res.BlockID, phys)
	if !ok {
		return "", false
	}
	return fmt.Sprintf("0x%02x@%#x", v, r.Start), true
}

func hashString(s string) uint32 {
	// FNV-1a，避免引入 map 随机性，保证合成字节可复现。
	const offset32 = 2166136261
	h := uint32(offset32)
	for i := 0; i < len(s); i++ {
		h ^= uint32(s[i])
		h *= 16777619
	}
	return h
}

// ---- 区间扫描（事件点切分，复杂度只与映射条目数相关，与 LogicalSize 无关）----

type piece struct {
	rng    Range
	status Verdict
	res    Resolution
}

// sourcePieces 把一个来源在 [lo,hi) 内的解析结果切成同态片段。
// 用“边界点 + 每段一次解析”，而不是逐字节扫描。
func (e *Engine) sourcePieces(c *Catalog, genID string, lo, hi int64) []piece {
	bounds := map[int64]struct{}{lo: {}, hi: {}}
	gen, ok := c.Generations[genID]
	if !ok {
		// 代际缺失本身就是一个覆盖全区间的 UNPROVEN。
		return []piece{{rng: Range{lo, hi}, status: StatusUnproven,
			res: e.resolveGeneration(c, genID, lo)}}
	}
	for i := range gen.Direct {
		d := gen.Direct[i].Log
		if d.Start > lo {
			bounds[d.Start] = struct{}{}
		}
		if d.End < hi {
			bounds[d.End] = struct{}{}
		}
	}
	for _, t := range gen.Tables {
		if t.Cover.Start > lo {
			bounds[t.Cover.Start] = struct{}{}
		}
		if t.Cover.End < hi {
			bounds[t.Cover.End] = struct{}{}
		}
	}
	pts := make([]int64, 0, len(bounds))
	for p := range bounds {
		if p >= lo && p <= hi {
			pts = append(pts, p)
		}
	}
	sort.Slice(pts, func(i, j int) bool { return pts[i] < pts[j] })

	out := make([]piece, 0, len(pts)-1)
	for i := 0; i+1 < len(pts); i++ {
		s, en := pts[i], pts[i+1]
		if s >= en {
			continue
		}
		mid := s // 片段内同态，取左端点解析即可代表整段
		res := e.resolveGeneration(c, genID, mid)
		out = append(out, piece{rng: Range{s, en}, status: res.Status, res: res})
	}
	return out
}

// ReplicaInfo 是某个仍可读取副本在一个残留片段上的证据。
type ReplicaInfo struct {
	Source       Source `json:"source"`
	Status       string `json:"status"`
	Reason       string `json:"reason,omitempty"`
	BlockID      string `json:"block_id,omitempty"`
	VisibleValue string `json:"visible_value,omitempty"`
	ChainLength  int    `json:"chain_length"`
	Chain        []Hop  `json:"chain,omitempty"`
}

// Run 是合并后结论一致的连续字节片段。
type Run struct {
	Range    Range         `json:"range"`
	Status   Verdict       `json:"-"`
	StatusS  string        `json:"status"`
	Replicas []ReplicaInfo `json:"replicas"`
	// ShortestChain 是该片段上最短的反向引用链（按跳数）。
	ShortestChain []Hop `json:"shortest_chain,omitempty"`
}

// DirectiveReport 是一条擦除指令的复核结论。
type DirectiveReport struct {
	Directive EraseDirective `json:"directive"`
	Runs      []Run          `json:"runs"`
	// Residual 是仍有副本可读取的最小并集区间（逐段并集，不把空洞算进去）。
	ResidualRanges []Range `json:"residual_ranges"`
	// ResidualSpan 是包住全部残留字节的最小单区间 [最早, 最晚)。
	ResidualSpan *Range `json:"residual_span,omitempty"`
	// EarliestResidual 是最早的残留字节偏移；无残留时为 nil。
	EarliestResidual *int64 `json:"earliest_residual,omitempty"`
	// ShortestChainGlobal 是整条指令上最短的反向引用链。
	ShortestChainGlobal []Hop `json:"shortest_chain_global,omitempty"`
	ReadableBytes       int64 `json:"readable_bytes"`
	UnprovenBytes       int64 `json:"unproven_bytes"`
	ErasedBytes         int64 `json:"erased_bytes"`
}

// Sweep 对一条擦除指令做完整反向复核。
// 合并规则（保守）：
//   - 任一来源 READABLE => READABLE（部分写只遮住登记字节，其余字节仍可读）；
//   - 否则任一来源 UNPROVEN => UNPROVEN（证据不足，绝不宣称已擦除）；
//   - 所有来源都给出完整证据的 NoMapping => ERASED。
func (e *Engine) Sweep(c *Catalog, d EraseDirective) DirectiveReport {
	sources, _, _ := liveSources(c)
	lo, hi := d.Range.Start, d.Range.End

	// 每个来源切成同态片段，再按边界点做多路合并。
	allPieces := make([][]piece, len(sources))
	boundSet := map[int64]struct{}{lo: {}, hi: {}}
	for i, src := range sources {
		ps := e.sourcePieces(c, src.Generation, lo, hi)
		allPieces[i] = ps
		for _, p := range ps {
			boundSet[p.rng.Start] = struct{}{}
			boundSet[p.rng.End] = struct{}{}
		}
	}
	bounds := make([]int64, 0, len(boundSet))
	for p := range boundSet {
		bounds = append(bounds, p)
	}
	sort.Slice(bounds, func(i, j int) bool { return bounds[i] < bounds[j] })

	runs := make([]Run, 0)
	for idx := 0; idx+1 < len(bounds); idx++ {
		s, en := bounds[idx], bounds[idx+1]
		if s < lo || en > hi || s >= en {
			continue
		}
		seg := Range{s, en}
		merged := StatusNoMapping
		var reps []ReplicaInfo
		var shortest []Hop
		for i, src := range sources {
			p := findPiece(allPieces[i], s)
			if p == nil {
				continue
			}
			info := ReplicaInfo{
				Source: src, Status: p.status.String(),
				Reason: string(p.res.Reason), BlockID: p.res.BlockID,
				ChainLength: len(p.res.Hops), Chain: p.res.Hops,
			}
			if p.status == StatusReadable {
				if val, ok := e.previewValue(c, src, seg, p.res); ok {
					info.VisibleValue = val
				}
				if shortest == nil || len(p.res.Hops) < len(shortest) {
					shortest = append([]Hop(nil), p.res.Hops...)
				}
			}
			reps = append(reps, info)
			merged = mergeVerdict(merged, p.status)
		}
		if len(runs) > 0 && runs[len(runs)-1].StatusS == merged.String() &&
			runs[len(runs)-1].Range.End == seg.Start {
			prev := &runs[len(runs)-1]
			prev.Range.End = seg.End
			prev.Replicas = append(prev.Replicas, reps...)
			// 合并相邻同态片段时，最短链必须在两段之间取最小，否则会只保留首段的链。
			if merged == StatusReadable {
				prev.ShortestChain = minHops(prev.ShortestChain, shortest)
			} else {
				prev.ShortestChain = nil
			}
		} else {
			runs = append(runs, Run{
				Range: seg, Status: merged, StatusS: merged.String(),
				Replicas: reps, ShortestChain: shortest,
			})
		}
	}

	rep := DirectiveReport{Directive: d, Runs: runs}
	var residual []Range
	var globalShortest []Hop
	for _, r := range runs {
		switch r.Status {
		case StatusReadable:
			rep.ReadableBytes += r.Range.Len()
			residual = append(residual, r.Range)
			if rep.EarliestResidual == nil || r.Range.Start < *rep.EarliestResidual {
				v := r.Range.Start
				rep.EarliestResidual = &v
			}
			if r.ShortestChain != nil && (globalShortest == nil || len(r.ShortestChain) < len(globalShortest)) {
				globalShortest = append([]Hop(nil), r.ShortestChain...)
			}
		case StatusUnproven:
			rep.UnprovenBytes += r.Range.Len()
		default:
			rep.ErasedBytes += r.Range.Len()
		}
	}
	rep.ResidualRanges = mergeRanges(residual)
	if len(rep.ResidualRanges) > 0 {
		span := Range{Start: rep.ResidualRanges[0].Start, End: rep.ResidualRanges[len(rep.ResidualRanges)-1].End}
		rep.ResidualSpan = &span
	}
	rep.ShortestChainGlobal = globalShortest
	return rep
}

func findPiece(ps []piece, start int64) *piece {
	// 片段按序排列；条目数很少，线性定位并确认包含关系。
	for i := range ps {
		if ps[i].rng.Contains(start) {
			return &ps[i]
		}
	}
	return nil
}

// mergeVerdict 实现 READABLE > UNPROVEN > ERASED 的保守偏序。
func mergeVerdict(a, b Verdict) Verdict {
	if a == StatusReadable || b == StatusReadable {
		return StatusReadable
	}
	if a == StatusUnproven || b == StatusUnproven {
		return StatusUnproven
	}
	return StatusNoMapping
}

// minHops 返回跳数更短的引用链；nil 视为“尚无可选链”。
func minHops(a, b []Hop) []Hop {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	case len(b) < len(a):
		return b
	default:
		return a
	}
}

// mergeRanges 把相邻/相交的残留区间合并为最小并集表达。
func mergeRanges(in []Range) []Range {
	if len(in) == 0 {
		return nil
	}
	sorted := append([]Range(nil), in...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Start < sorted[j].Start })
	out := []Range{sorted[0]}
	for _, r := range sorted[1:] {
		last := &out[len(out)-1]
		if r.Start <= last.End {
			if r.End > last.End {
				last.End = r.End
			}
		} else {
			out = append(out, r)
		}
	}
	return out
}

// Fanout 描述跨块错位的大区间实际展开了多少底层块。
type Fanout struct {
	Directive       EraseDirective `json:"directive"`
	TouchedBlocks   []string       `json:"touched_blocks"`
	TouchedCount    int            `json:"touched_count"`
	FullMapBlocks   int            `json:"full_map_blocks"`
	UntouchedBlocks int            `json:"untouched_count"`
	SpanBytes       int64          `json:"span_bytes"`
	// SlackBytes 是被展开的物理块中未被指令覆盖的字节总量（头尾错位 + 共享块尾部）。
	SlackBytes      int64 `json:"slack_bytes"`
	FirstTouchedOff int64 `json:"first_touched_off"`
	LastTouchedEnd  int64 `json:"last_touched_end"`
}

// ComputeFanout 只遍历实际映射条目，统计被改动范围展开的底层物理块集合，
// 并与全量图（所有现存代际可达的块）对比差异，不触碰逻辑地址空间。
func (e *Engine) ComputeFanout(c *Catalog, d EraseDirective) Fanout {
	touched := map[string]struct{}{}
	// covered[block] 为该块被指令实际覆盖的块内物理区间（按 extent 折算）。
	covered := map[string][]Range{}
	var firstOff, lastEnd int64 = d.Range.End, d.Range.Start

	add := func(ex Extent) {
		ov, ok := d.Range.Intersect(ex.Log)
		if !ok {
			return
		}
		touched[ex.BlockID] = struct{}{}
		if ov.Start < firstOff {
			firstOff = ov.Start
		}
		if ov.End > lastEnd {
			lastEnd = ov.End
		}
		skip := ov.Start - ex.Log.Start
		phys := Range{Start: ex.PhysOff + skip, End: ex.PhysOff + skip + ov.Len()}
		covered[ex.BlockID] = append(covered[ex.BlockID], phys)
	}
	visitGen := func(gen *IndexGeneration) {
		for _, ex := range gen.Direct {
			add(ex)
		}
		for _, ref := range gen.Tables {
			tbl := c.Tables[ref.TableID]
			if tbl == nil || !tbl.Present {
				continue
			}
			for _, ex := range tbl.Extents {
				add(ex)
			}
		}
	}
	for _, gen := range c.Generations {
		visitGen(gen)
	}

	full := map[string]struct{}{}
	for _, gen := range c.Generations {
		for _, ex := range gen.Direct {
			full[ex.BlockID] = struct{}{}
		}
		for _, ref := range gen.Tables {
			tbl := c.Tables[ref.TableID]
			if tbl == nil || !tbl.Present {
				continue
			}
			for _, ex := range tbl.Extents {
				full[ex.BlockID] = struct{}{}
			}
		}
	}

	ids := make([]string, 0, len(touched))
	var slack int64
	for id := range touched {
		ids = append(ids, id)
		blk := c.Blocks[id]
		if blk == nil {
			continue // 悬空块：无长度可计，结论由 Sweep 报 UNPROVEN
		}
		used := int64(0)
		for _, r := range mergeRanges(covered[id]) {
			used += r.Len()
		}
		s := blk.Length() - used
		if s > 0 {
			slack += s
		}
	}
	sort.Strings(ids)
	untouched := 0
	for id := range full {
		if _, ok := touched[id]; !ok {
			untouched++
		}
	}
	fan := Fanout{
		Directive:       d,
		TouchedBlocks:   ids,
		TouchedCount:    len(ids),
		FullMapBlocks:   len(full),
		UntouchedBlocks: untouched,
		SlackBytes:      slack,
	}
	// 没有触及任何块时，跨度与首尾偏移保持零值，避免出现负跨度。
	if len(ids) > 0 {
		fan.SpanBytes = lastEnd - firstOff
		fan.FirstTouchedOff = firstOff
		fan.LastTouchedEnd = lastEnd
	}
	return fan
}
