package residual

// 本文件构造纯内存合成映射，不进行任何文件/盘符 I/O。
// 三份映射：
//   - FixtureA：索引已落盘但活跃指针未切换（新代际只在磁盘上，没人引用）。
//   - FixtureB：短分片已发布，但旧读者仍固定在发布前的映射上。
//   - FixtureLarge：稀疏大窗口，用于跨块错位扇出与“禁止逐字节遍历”的读计数证明。

func mkData(tag byte, n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = tag ^ byte(i&0xff)
	}
	return b
}

func blk(id string, data []byte, refs int) *PhysicalBlock {
	return &PhysicalBlock{ID: id, Data: data, Present: true, RefCount: refs}
}

func sparseBlk(id string, size int64, refs int) *PhysicalBlock {
	return &PhysicalBlock{ID: id, Sparse: true, BlockSize: size, Present: true, RefCount: refs}
}

// FixtureA 模拟“索引落盘但指针未切换”。
//
//	gen-1 是当前活跃指针；gen-2 已写好新映射（含释放/去重/压缩/新下层表），
//	但 ActiveGeneration 仍指向 gen-1，因此 gen-2 的任何“擦除效果”都尚未生效，
//	旧字节仍可通过活跃指针、保留快照和固定读者读出。
func FixtureA() *Catalog {
	const bs int64 = 4096
	blocks := map[string]*PhysicalBlock{
		// 普通 COW 块，被 gen-1 与保留快照共享。
		"pa-1": blk("pa-1", mkData(0xA1, int(bs)), 2),
		"pa-2": blk("pa-2", mkData(0xA2, int(bs)), 2),
		// 短分片宿主块：两个短分片各占块的一段，尾部被另一映射共享。
		"pa-shared": blk("pa-shared", mkData(0x5A, int(bs)), 3),
		// gen-2 声称已释放的块（悬空引用证据）。
		"pa-freed": {ID: "pa-freed", Data: mkData(0xF1, int(bs)), Present: false, RefCount: 0},
		// gen-2 的去重条目指向它，但引用计数已归零 => 去重引用失效。
		"pa-ded": blk("pa-ded", mkData(0xDD, int(bs)), 0),
		// 压缩块：pa-zip-good 覆盖完整；pa-zip-bad 解压长度不足。
		"pa-zip-good": {ID: "pa-zip-good", Data: mkData(0x70, int(bs)), Present: true, RefCount: 1,
			Compressed: &CompressionInfo{Algorithm: "synth-zstd", StoredLength: 1201, StoredCRC: 0x1234, InflatedLength: bs}},
		"pa-zip-bad": {ID: "pa-zip-bad", Data: mkData(0x71, int(bs)), Present: true, RefCount: 1,
			Compressed: &CompressionInfo{Algorithm: "synth-zstd", StoredLength: 300, StoredCRC: 0x5678, InflatedLength: 512}},
	}
	tables := map[string]*ExtentTable{
		// 现存下层表，持有 pa-1/pa-2 的映射。
		"ta-base": {ID: "ta-base", Present: true, Extents: []Extent{
			{Log: Range{0, bs}, BlockID: "pa-1", PhysOff: 0},
			{Log: Range{bs, 2 * bs}, BlockID: "pa-2", PhysOff: 0},
		}},
		// gen-2 引用的新下层表，但该表已遗失 => 只能 UNPROVEN。
		"ta-lost": {ID: "ta-lost", Present: false},
	}
	generations := map[string]*IndexGeneration{
		"gen-1": {
			ID: "gen-1",
			Direct: []Extent{
				// 短分片：逻辑 8K..9K 映射到共享块的 100..1124（一段）。
				{Log: Range{2 * bs, 2*bs + 1024}, BlockID: "pa-shared", PhysOff: 100},
				// 同块尾部的另一段被另一逻辑区间共享（共享块尾部）。
				{Log: Range{2*bs + 1024, 2*bs + 2048}, BlockID: "pa-shared", PhysOff: bs - 1024},
				// 压缩块完整覆盖。
				{Log: Range{3 * bs, 4 * bs}, BlockID: "pa-zip-good", PhysOff: 0},
				// 压缩覆盖不足块。
				{Log: Range{4 * bs, 5 * bs}, BlockID: "pa-zip-bad", PhysOff: 0},
			},
			Tables:  []TableRef{{TableID: "ta-base", Cover: Range{0, 2 * bs}}},
			Comment: "活跃指针（旧代际）",
		},
		"gen-2": {
			ID: "gen-2",
			Direct: []Extent{
				// 新代际宣称首块改为悬空块。
				{Log: Range{0, bs}, BlockID: "pa-freed", PhysOff: 0},
				// 去重引用失效。
				{Log: Range{bs, 2 * bs}, BlockID: "pa-ded", PhysOff: 0},
			},
			Tables:  []TableRef{{TableID: "ta-lost", Cover: Range{2 * bs, 6 * bs}}},
			Comment: "已落盘但指针未切换：没有任何活跃来源引用本代",
		},
	}
	return &Catalog{
		Name: "A-index-flushed-pointer-not-switched", BlockSize: bs, LogicalSize: 8 * bs, NowSeq: 500,
		Blocks: blocks, Tables: tables, Generations: generations,
		ActiveGeneration: "gen-1",
		Snapshots: []Snapshot{
			{ID: "snap-old", Generation: "gen-1", Branch: "main", Retained: true, Written: 100, Expires: 900},
			{ID: "snap-dropped", Generation: "gen-1", Branch: "main", Retained: false, Dropped: true, Written: 90, Expires: 200},
		},
		Readers: []Reader{
			{ID: "reader-pin", Generation: "gen-1", Active: true},
			{ID: "reader-gone", Generation: "gen-1", Active: false, Expired: true},
		},
		Directives: []EraseDirective{
			{ID: "EA1", Range: Range{100, 200}, Comment: "部分写：只遮住 100..200，整块仍须可读"},
			{ID: "EA2", Range: Range{0, bs}, Comment: "gen-2 想释放首块，但指针未切换"},
			{ID: "EA3", Range: Range{bs, 2 * bs}, Comment: "gen-2 去重失效条目，活跃指针仍读旧块"},
			{ID: "EA4", Range: Range{4*bs + 1024, 4*bs + 2048}, Comment: "压缩覆盖不足：证据不足"},
			{ID: "EA5", Range: Range{5*bs + 100, 5*bs + 1000}, Comment: "活跃指针在该范围无任何映射（完整证据下的空洞）；gen-2 的遗失表覆盖另一区间"},
			{ID: "EA6", Range: Range{6 * bs, 7 * bs}, Comment: "所有来源完整证据下的空洞 => 已擦除"},
			{ID: "EA7", Range: Range{2*bs + 10, 2*bs + 30}, Comment: "共享块短分片中的残留字节"},
		},
	}
}

// FixtureB 模拟“短分片已发布后，旧读者仍固定映射”。
//
//	gen-1 为发布前布局；gen-2 发布短分片并打洞（活跃指针已切到 gen-2）；
//	gen-3 是发散分支快照。旧读者 reader-legacy 仍固定 gen-1，
//	因此 gen-2 中“已发布擦除”的字节在旧读者处依旧可读。
func FixtureB() *Catalog {
	const bs int64 = 4096
	blocks := map[string]*PhysicalBlock{
		"pb-1":    blk("pb-1", mkData(0xB1, int(bs)), 2),
		"pb-2":    blk("pb-2", mkData(0xB2, int(bs)), 2),
		"pb-frag": blk("pb-frag", mkData(0xF9, int(bs)), 3), // 短分片宿主，三代际共享
		"pb-free": {ID: "pb-free", Data: mkData(0x00, int(bs)), Present: false, RefCount: 0},
		"pb-zip": {ID: "pb-zip", Data: mkData(0x77, int(bs)), Present: true, RefCount: 1,
			Compressed: &CompressionInfo{Algorithm: "synth-zstd", StoredLength: 900, StoredCRC: 0x999, InflatedLength: bs}},
		"pb-branch": blk("pb-branch", mkData(0xC3, int(bs)), 1), // 发散分支独有块
	}
	tables := map[string]*ExtentTable{
		"tb-base": {ID: "tb-base", Present: true, Extents: []Extent{
			{Log: Range{0, bs}, BlockID: "pb-1", PhysOff: 0},
			{Log: Range{bs, 2 * bs}, BlockID: "pb-2", PhysOff: 0},
		}},
		"tb-lost": {ID: "tb-lost", Present: false},
	}
	generations := map[string]*IndexGeneration{
		"gen-1": {
			ID:      "gen-1",
			Direct:  []Extent{{Log: Range{2 * bs, 3 * bs}, BlockID: "pb-frag", PhysOff: 0}},
			Tables:  []TableRef{{TableID: "tb-base", Cover: Range{0, 2 * bs}}},
			Comment: "发布前布局，被旧读者固定",
		},
		"gen-2": {
			ID: "gen-2",
			Direct: []Extent{
				// 发布后的短分片：只保留块内 0..512 一段，其余打洞。
				{Log: Range{2 * bs, 2*bs + 512}, BlockID: "pb-frag", PhysOff: 0},
				// 压缩块。
				{Log: Range{3 * bs, 4 * bs}, BlockID: "pb-zip", PhysOff: 0},
			},
			Tables: []TableRef{
				{TableID: "tb-base", Cover: Range{0, bs}}, // 仅保留首块下层引用
				{TableID: "tb-lost", Cover: Range{4 * bs, 5 * bs}},
			},
			Comment: "短分片发布后的活跃代际",
		},
		"gen-3": {
			ID: "gen-3",
			Direct: []Extent{
				{Log: Range{0, bs}, BlockID: "pb-branch", PhysOff: 0},
				{Log: Range{2 * bs, 2*bs + 512}, BlockID: "pb-frag", PhysOff: 0},
			},
			Tables:  []TableRef{{TableID: "tb-base", Cover: Range{0, 2 * bs}}},
			Comment: "发散快照分支：首块内容与主线不同",
		},
	}
	return &Catalog{
		Name: "B-short-fragment-published-legacy-reader-pinned", BlockSize: bs, LogicalSize: 8 * bs, NowSeq: 800,
		Blocks: blocks, Tables: tables, Generations: generations,
		ActiveGeneration: "gen-2",
		Snapshots: []Snapshot{
			{ID: "snap-main", Generation: "gen-2", Branch: "main", Retained: true, Written: 600, Expires: 1200},
			{ID: "snap-branch", Generation: "gen-3", Branch: "feature-x", Retained: true, Written: 650, Expires: 1200},
		},
		Readers: []Reader{
			{ID: "reader-legacy", Generation: "gen-1", Active: true},
			{ID: "reader-new", Generation: "gen-2", Active: true},
		},
		Directives: []EraseDirective{
			{ID: "EB1", Range: Range{2*bs + 600, 2*bs + 700}, Comment: "短分片发布后打洞区，旧读者仍固定旧映射"},
			{ID: "EB2", Range: Range{bs + 10, bs + 20}, Comment: "gen-2 已删下层引用，gen-1 旧读者仍可读"},
			{ID: "EB3", Range: Range{2*bs + 10, 2*bs + 20}, Comment: "短分片保留段：所有来源可读"},
			{ID: "EB4", Range: Range{5 * bs, 6 * bs}, Comment: "无任何来源映射 => 已擦除"},
			{ID: "EB5", Range: Range{4*bs + 50, 4*bs + 60}, Comment: "遗失下层表：未证，不得宣称擦除"},
			{ID: "EB6", Range: Range{0, 10}, Comment: "发散分支：主线与分支给出不同可见值"},
			{ID: "EB7", Range: Range{2*bs + 400, 2*bs + 600}, Comment: "跨短分片边界：前半可读，后半仅旧读者可读"},
		},
	}
}

// FixtureLarge 构造稀疏大窗口：逻辑空间以 TiB 计，但映射条目只有 O(几十)。
// logicalScale 仅放大 LogicalSize（扩大空闲空洞），不增加任何映射，
// 用以证明区间扫描的读取计数与逻辑地址空间大小无关。
func FixtureLarge(logicalScale int64) *Catalog {
	const bs int64 = 64 * 1024                  // 64 KiB 块
	const window int64 = 64                     // 每个映射窗口 64 块 = 4 MiB
	baseSize := int64(256) * 1024 * 1024 * 1024 // 名义 256 GiB 逻辑空间
	logical := baseSize
	if logicalScale > 1 {
		logical *= logicalScale
	}
	blocks := map[string]*PhysicalBlock{}
	// 两个高偏移稀疏窗口，共 128 块，内容按需现算，不占内存。
	var win1, win2 []Extent
	base1 := int64(100) * 1024 * 1024 * 1024 // 100 GiB 处
	base2 := int64(200) * 1024 * 1024 * 1024 // 200 GiB 处
	for i := int64(0); i < window; i++ {
		id1 := "pl-w1-" + itoa(i)
		id2 := "pl-w2-" + itoa(i)
		blocks[id1] = sparseBlk(id1, bs, 2)
		blocks[id2] = sparseBlk(id2, bs, 1)
		win1 = append(win1, Extent{Log: Range{base1 + i*bs, base1 + (i+1)*bs}, BlockID: id1, PhysOff: 0})
		win2 = append(win2, Extent{Log: Range{base2 + i*bs, base2 + (i+1)*bs}, BlockID: id2, PhysOff: 0})
	}
	// 头部小窗口：含部分写块、压缩块与悬空块。
	head := int64(4 * 1024 * 1024) // 4 MiB
	blocks["pl-head-1"] = sparseBlk("pl-head-1", bs, 2)
	blocks["pl-head-2"] = sparseBlk("pl-head-2", bs, 1)
	blocks["pl-freed"] = &PhysicalBlock{ID: "pl-freed", Sparse: true, BlockSize: bs, Present: false, RefCount: 0}
	blocks["pl-zip"] = &PhysicalBlock{ID: "pl-zip", Sparse: true, BlockSize: bs, Present: true, RefCount: 1,
		Compressed: &CompressionInfo{Algorithm: "synth-zstd", StoredLength: 20480, InflatedLength: bs}}
	tables := map[string]*ExtentTable{
		"tl-win1": {ID: "tl-win1", Present: true, Extents: win1},
		"tl-win2": {ID: "tl-win2", Present: true, Extents: win2},
		"tl-lost": {ID: "tl-lost", Present: false},
	}
	generations := map[string]*IndexGeneration{
		"gen-1": {
			ID: "gen-1",
			Direct: []Extent{
				{Log: Range{0, bs}, BlockID: "pl-head-1", PhysOff: 0},
				{Log: Range{bs, 2 * bs}, BlockID: "pl-head-2", PhysOff: 0},
				{Log: Range{2 * bs, 3 * bs}, BlockID: "pl-zip", PhysOff: 0},
			},
			Tables: []TableRef{
				{TableID: "tl-win1", Cover: Range{base1, base1 + window*bs}},
				{TableID: "tl-win2", Cover: Range{base2, base2 + window*bs}},
			},
			Comment: "大窗口基线代际",
		},
		"gen-2": {
			ID: "gen-2",
			Direct: []Extent{
				// 部分写：新块只覆盖块内 1000..2000 对应的逻辑字节，其余仍走旧块。
				{Log: Range{1000, 2000}, BlockID: "pl-freed", PhysOff: 1000},
			},
			Tables: []TableRef{
				{TableID: "tl-lost", Cover: Range{head, head + bs}},
				{TableID: "tl-win1", Cover: Range{base1, base1 + window*bs}},
			},
			Comment: "部分写 + 遗失下层表代际",
		},
	}
	// 跨块错位指令：起点在块内 100，终点在 37 块之后的块内 200。
	misStart := base1 + 100
	misEnd := base1 + 37*bs + 200
	return &Catalog{
		Name: "large-sparse-misaligned", BlockSize: bs, LogicalSize: logical, NowSeq: 1000,
		Blocks: blocks, Tables: tables, Generations: generations,
		ActiveGeneration: "gen-1",
		Snapshots: []Snapshot{
			{ID: "snap-large", Generation: "gen-1", Branch: "main", Retained: true, Written: 900, Expires: 2000},
			// 固定在部分写代际上的保留快照，使 gen-2 的遮蔽与遗失表路径进入复核。
			{ID: "snap-partial", Generation: "gen-2", Branch: "main", Retained: true, Written: 950, Expires: 2000},
		},
		Readers: []Reader{{ID: "reader-large", Generation: "gen-1", Active: true}},
		Directives: []EraseDirective{
			{ID: "EL1", Range: Range{misStart, misEnd}, Comment: "跨 38 个 64KiB 块的错位大区间"},
			{ID: "EL2", Range: Range{1000, 2000}, Comment: "部分写：只遮 1000 字节，不得判整块不存在"},
			{ID: "EL3", Range: Range{head + 10, head + 20}, Comment: "遗失下层表 => 未证"},
		},
	}
}

// itoa 是 strconv.Itoa 的本地别名，避免在构造器里反复导入。
func itoa(i int64) string {
	if i == 0 {
		return "0"
	}
	neg := i < 0
	if neg {
		i = -i
	}
	var buf [20]byte
	pos := len(buf)
	for i > 0 {
		pos--
		buf[pos] = byte('0' + i%10)
		i /= 10
	}
	if neg {
		pos--
		buf[pos] = '-'
	}
	return string(buf[pos:])
}

// AllCatalogs 返回全部合成映射，供 CLI 与测试复用。
func AllCatalogs() []*Catalog {
	return []*Catalog{FixtureA(), FixtureB(), FixtureLarge(1)}
}
