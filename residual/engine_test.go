package residual

import (
	"testing"
)

// findReport 在报告里按指令 ID 取出对应结论。
func findReport(t *testing.T, c *Catalog, id string) DirectiveReport {
	t.Helper()
	e := NewEngine()
	for _, d := range c.Directives {
		if d.ID == id {
			return e.Sweep(c, d)
		}
	}
	t.Fatalf("directive %s not found in %s", id, c.Name)
	return DirectiveReport{}
}

// wantCounts 描述一条指令的期望三态字节数。
type wantCounts struct {
	readable, unproven, erased int64
}

func TestFixtureADirectives(t *testing.T) {
	c := FixtureA()
	bs := c.BlockSize
	cases := map[string]wantCounts{
		// EA1：gen-1 经下层表读到 pa-1，部分写只遮 100 字节，整块其余部分仍可读。
		"EA1": {readable: 100, unproven: 0, erased: 0},
		// EA2：gen-2 的悬空块没有任何活跃来源引用，活跃指针仍读 pa-1。
		"EA2": {readable: bs, unproven: 0, erased: 0},
		// EA3：同理，去重失效只存在于未切换的 gen-2。
		"EA3": {readable: bs, unproven: 0, erased: 0},
		// EA4：活跃指针直接指向压缩覆盖不足块 => 未证。
		"EA4": {readable: 0, unproven: 1024, erased: 0},
		// EA5：gen-1 在该逻辑范围无任何 extent/表覆盖 => 完整证据下的空洞。
		"EA5": {readable: 0, unproven: 0, erased: 900},
		// EA6：所有来源都没有映射 => 已擦除。
		"EA6": {readable: 0, unproven: 0, erased: bs},
		// EA7：共享块短分片仍可读取。
		"EA7": {readable: 20, unproven: 0, erased: 0},
	}
	for id, want := range cases {
		rep := findReport(t, c, id)
		if rep.ReadableBytes != want.readable || rep.UnprovenBytes != want.unproven || rep.ErasedBytes != want.erased {
			t.Errorf("%s: got (r=%d u=%d e=%d), want (r=%d u=%d e=%d)",
				id, rep.ReadableBytes, rep.UnprovenBytes, rep.ErasedBytes,
				want.readable, want.unproven, want.erased)
		}
	}

	// 指针未切换的核心断言：gen-2 不在任何活跃来源里。
	rep := findReport(t, c, "EA2")
	for _, run := range rep.Runs {
		for _, rc := range run.Replicas {
			if rc.Source.Generation == "gen-2" {
				t.Errorf("EA2 不应出现 gen-2 副本，但找到 %+v", rc.Source)
			}
		}
	}
	// 最早残留字节必须就是指令起点；最短反向引用链应存在且首跳为 index。
	ea1 := findReport(t, c, "EA1")
	if ea1.EarliestResidual == nil || *ea1.EarliestResidual != 100 {
		t.Errorf("EA1 earliest residual = %v, want 100", ea1.EarliestResidual)
	}
	if len(ea1.ShortestChainGlobal) == 0 || ea1.ShortestChainGlobal[0].Kind != "index" {
		t.Errorf("EA1 shortest chain 异常: %+v", ea1.ShortestChainGlobal)
	}
}

func TestFixtureBDirectives(t *testing.T) {
	c := FixtureB()
	cases := map[string]wantCounts{
		// EB1：gen-2 打洞（NoMapping），但旧读者固定 gen-1 仍读 pb-frag。
		"EB1": {readable: 100, unproven: 0, erased: 0},
		// EB2：gen-2 删掉了第二块的下层引用，gen-1 旧读者仍读 pb-2。
		"EB2": {readable: 10, unproven: 0, erased: 0},
		// EB3：短分片保留段，所有来源可读。
		"EB3": {readable: 10, unproven: 0, erased: 0},
		// EB4：无任何来源映射。
		"EB4": {readable: 0, unproven: 0, erased: c.BlockSize},
		// EB5：gen-2 遗失下层表 => 合并为未证（即使其他来源是空洞）。
		"EB5": {readable: 0, unproven: 10, erased: 0},
		// EB6：主线与发散分支都可读，但可见值不同。
		"EB6": {readable: 10, unproven: 0, erased: 0},
		// EB7：跨短分片边界，两段都应存在残留（旧读者覆盖后半）。
		"EB7": {readable: 200, unproven: 0, erased: 0},
	}
	for id, want := range cases {
		rep := findReport(t, c, id)
		if rep.ReadableBytes != want.readable || rep.UnprovenBytes != want.unproven || rep.ErasedBytes != want.erased {
			t.Errorf("%s: got (r=%d u=%d e=%d), want (r=%d u=%d e=%d)",
				id, rep.ReadableBytes, rep.UnprovenBytes, rep.ErasedBytes,
				want.readable, want.unproven, want.erased)
		}
	}

	// EB6：发散分支必须给出与主线不同的块/可见值。
	eb6 := findReport(t, c, "EB6")
	values := map[string]string{}
	for _, run := range eb6.Runs {
		for _, rc := range run.Replicas {
			if rc.VisibleValue != "" {
				values[rc.Source.ID] = rc.VisibleValue
			}
		}
	}
	if values["snap-branch"] == "" || values["snap-branch"] == values["reader-new"] {
		t.Errorf("EB6 发散分支可见值未区分: %+v", values)
	}

	// EB1 必须能看到固定在 gen-1 的旧读者贡献 READABLE。
	eb1 := findReport(t, c, "EB1")
	foundLegacy := false
	for _, run := range eb1.Runs {
		for _, rc := range run.Replicas {
			if rc.Source.ID == "reader-legacy" && rc.Status == "READABLE" {
				foundLegacy = true
			}
		}
	}
	if !foundLegacy {
		t.Errorf("EB1 未发现旧读者 reader-legacy 的可读副本")
	}
}

// TestPartialWriteDoesNotEraseWholeBlock 是题面硬约束：
// 任意部分写必须精确遮住指定字节，不能把整块判作不存在。
func TestPartialWriteDoesNotEraseWholeBlock(t *testing.T) {
	c := FixtureLarge(1)
	// EL2 只覆盖 1000..2000（1000 字节），所在块 64KiB；
	// gen-1 来源对整块仍可读，合并结论必须是 READABLE，且残留只精确等于该区间。
	rep := findReport(t, c, "EL2")
	if rep.ReadableBytes != 1000 || rep.ErasedBytes != 0 {
		t.Fatalf("EL2 got r=%d u=%d e=%d, want readable=1000 erased=0",
			rep.ReadableBytes, rep.UnprovenBytes, rep.ErasedBytes)
	}
	for _, run := range rep.Runs {
		if run.Range.Len() > 1000 {
			t.Errorf("部分写出现超过目标长度的片段 %s", run.Range)
		}
	}
}

// TestLargeFanout 验证跨块错位区间实际展开的底层块数与全量图差异。
func TestLargeFanout(t *testing.T) {
	c := FixtureLarge(1)
	e := NewEngine()
	var fan Fanout
	for _, d := range c.Directives {
		if d.ID == "EL1" {
			fan = e.ComputeFanout(c, d)
		}
	}
	// 起点块内偏移 100，终点在 37 块之后的块内 200 => 共触及 38 块。
	if fan.TouchedCount != 38 {
		t.Errorf("EL1 touched blocks = %d, want 38", fan.TouchedCount)
	}
	// 全量图：win1 64 + win2 64 + 头部 4 = 132 个被引用块。
	if fan.FullMapBlocks != 132 {
		t.Errorf("full map blocks = %d, want 132", fan.FullMapBlocks)
	}
	if fan.UntouchedBlocks != fan.FullMapBlocks-fan.TouchedCount {
		t.Errorf("untouched = %d, want %d", fan.UntouchedBlocks, fan.FullMapBlocks-fan.TouchedCount)
	}
	// 错位余量 = 头块少覆盖 100 字节 + 尾块少覆盖 (64KiB-200) 字节。
	wantSlack := int64(100) + (c.BlockSize - 200)
	if fan.SlackBytes != wantSlack {
		t.Errorf("slack = %d, want %d", fan.SlackBytes, wantSlack)
	}
}

// TestLargeNoBytewiseTraversal 是“大图禁止逐字节遍历整个逻辑地址空间”的证明：
// 把逻辑地址空间翻倍（只扩大空闲空洞，不加映射），读取计数必须完全不变，
// 且计数器规模与 LogicalSize（TiB 级）相比是常数级。
func TestLargeNoBytewiseTraversal(t *testing.T) {
	small := FixtureLarge(1)
	big := FixtureLarge(2)
	if big.LogicalSize != 2*small.LogicalSize {
		t.Fatalf("fixture scale broken: %d vs %d", big.LogicalSize, small.LogicalSize)
	}
	rs := BuildReport(small, false)
	rb := BuildReport(big, false)
	if rs.ReadCounters != rb.ReadCounters {
		t.Errorf("逻辑空间翻倍后读计数发生变化: small=%+v big=%+v", rs.ReadCounters, rb.ReadCounters)
	}
	// 字节读取只应来自可见值抽样（每条 READABLE 片段一次），远小于块大小。
	if rs.ReadCounters.ByteReads > int(small.BlockSize) {
		t.Errorf("字节读取 %d 异常，疑似逐字节遍历", rs.ReadCounters.ByteReads)
	}
	// 跨块错位指令的结论在两张图上必须逐字节一致。
	repS := findReport(t, small, "EL1")
	repB := findReport(t, big, "EL1")
	if repS.ReadableBytes != repB.ReadableBytes || repS.UnprovenBytes != repB.UnprovenBytes {
		t.Errorf("放大逻辑空间改变了 EL1 结论")
	}
}

// TestMissingLowerTableIsUnproven 硬约束：遗失下层表报未证，不宣称已擦除。
func TestMissingLowerTableIsUnproven(t *testing.T) {
	// 指令级：B 的 EB5 与 large 的 EL3 都有活跃来源命中遗失表。
	for _, tc := range []struct {
		cat *Catalog
		did string
	}{
		{FixtureB(), "EB5"},
		{FixtureLarge(1), "EL3"},
	} {
		rep := findReport(t, tc.cat, tc.did)
		if rep.UnprovenBytes == 0 || rep.ErasedBytes != 0 {
			t.Errorf("%s/%s 期望纯 UNPROVEN，得到 r=%d u=%d e=%d",
				tc.cat.Name, tc.did, rep.ReadableBytes, rep.UnprovenBytes, rep.ErasedBytes)
		}
	}
	// FixtureA 的遗失表只被未切换的 gen-2 引用：直接解析仍须保守报 UNPROVEN。
	c := FixtureA()
	e := NewEngine()
	res := e.resolveGeneration(c, "gen-2", 2*c.BlockSize+5)
	if res.Status != StatusUnproven || res.Reason != ReasonMissingTable {
		t.Errorf("遗失下层表解析 = %s/%s， want UNPROVEN/%s", res.Status, res.Reason, ReasonMissingTable)
	}
}

// TestNaiveCrossCheck 用朴素逐字节参考表对两份小图做全量交叉验证。
func TestNaiveCrossCheck(t *testing.T) {
	for _, c := range []*Catalog{FixtureA(), FixtureB()} {
		for _, d := range c.Directives {
			mism, err := CrossCheck(c, d)
			if err != nil {
				t.Fatalf("%s/%s: %v", c.Name, d.ID, err)
			}
			if len(mism) != 0 {
				t.Errorf("%s/%s 朴素表与引擎存在 %d 处不一致，首处: %+v",
					c.Name, d.ID, len(mism), mism[0])
			}
		}
	}
}

// TestRetentionAndReaderLifecycle 落实保留时间与读者生命周期。
func TestRetentionAndReaderLifecycle(t *testing.T) {
	c := FixtureA()
	sources, droppedSnaps, expiredReaders := liveSources(c)
	for _, s := range sources {
		if s.ID == "snap-dropped" || s.ID == "reader-gone" {
			t.Errorf("已删除快照/超时读者不应成为来源: %+v", s)
		}
	}
	if droppedSnaps != 1 || expiredReaders != 1 {
		t.Errorf("dropped=%d expired=%d, want 1/1", droppedSnaps, expiredReaders)
	}
}

// TestDedupInvalidAndFreedAreUnproven 验证悬空块与去重失效在“被实际引用”时为 UNPROVEN。
func TestDedupInvalidAndFreedAreUnproven(t *testing.T) {
	c := FixtureA()
	e := NewEngine()
	// gen-2 直接指向已释放块与零引用块（虽然 gen-2 未切换，解析器本身仍须保守）。
	freed := e.resolveGeneration(c, "gen-2", 10)
	if freed.Status != StatusUnproven || freed.Reason != ReasonBlockFreed {
		t.Errorf("悬空块解析 = %s/%s", freed.Status, freed.Reason)
	}
	dedup := e.resolveGeneration(c, "gen-2", c.BlockSize+10)
	if dedup.Status != StatusUnproven || dedup.Reason != ReasonRefInvalid {
		t.Errorf("去重失效解析 = %s/%s", dedup.Status, dedup.Reason)
	}
}

// TestResidualSpanAndChain 检查最小残留区间包络与最短链输出。
func TestResidualSpanAndChain(t *testing.T) {
	c := FixtureB()
	eb7 := findReport(t, c, "EB7")
	if eb7.ResidualSpan == nil || eb7.ResidualSpan.Start != c.BlockSize*2+400 {
		t.Errorf("EB7 残留包络异常: %+v", eb7.ResidualSpan)
	}
	if len(eb7.ResidualRanges) == 0 {
		t.Errorf("EB7 应至少有一个残留并集区间")
	}
	if len(eb7.ShortestChainGlobal) < 2 {
		t.Errorf("EB7 最短反向引用链过短: %+v", eb7.ShortestChainGlobal)
	}
	// 回归：EB7 由两段相邻 READABLE 合并而成，最短链必须是两段里的最小者（3 跳），
	// 不能因为只保留首段而被错误放大。
	if len(eb7.ShortestChainGlobal) != 3 {
		t.Errorf("EB7 全局最短链 = %d 跳， want 3: %+v", len(eb7.ShortestChainGlobal), eb7.ShortestChainGlobal)
	}
	// 至少存在一个被合并的多片段残留并集区间。
	if len(eb7.Runs) == 0 {
		t.Errorf("EB7 缺少结论片段")
	}
}
