// Package residual 对“纯合成”的存储块映射做只读退役复核。
//
// 本包只操作内存中的合成结构（逻辑区间、COW 块引用、短分片、压缩占用证据、
// 索引代际、快照、读者与保留策略），不打开、不枚举、不写入任何真实盘符。
// 所有数据均由 fixtures.go 在内存中构造；“物理块”只是带字节内容的 Go 结构体。
package residual

import "fmt"

// Range 是一个左闭右开的逻辑字节区间 [Start, End)，与真实磁盘几何无关。
type Range struct {
	Start int64 `json:"start"`
	End   int64 `json:"end"`
}

func (r Range) String() string {
	return fmt.Sprintf("[%#x,%#x)", r.Start, r.End)
}

// Len 返回区间长度。
func (r Range) Len() int64 { return r.End - r.Start }

// Contains 判断 off 是否落在区间内。
func (r Range) Contains(off int64) bool { return r.Start <= off && off < r.End }

// Overlaps 判断两个区间是否相交。
func (r Range) Overlaps(o Range) bool { return r.Start < o.End && o.Start < r.End }

// Intersect 返回交集；不相交时 ok 为 false。
func (r Range) Intersect(o Range) (Range, bool) {
	s := max64(r.Start, o.Start)
	e := min64(r.End, o.End)
	if s >= e {
		return Range{}, false
	}
	return Range{Start: s, End: e}, true
}

func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}
func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// CompressionInfo 是压缩块的占用证据。
// StoredLength 是压缩后实际占用的“物理”字节数；
// 若解压长度不能完整覆盖映射区间，则该证据不足以证明字节仍可读取。
type CompressionInfo struct {
	Algorithm    string `json:"algorithm"`
	StoredLength int64  `json:"stored_length"`
	StoredCRC    uint32 `json:"stored_crc"`
	// InflatedLength 为合成证据中记录的可解压长度；0 表示压缩流损坏/无法解压。
	InflatedLength int64 `json:"inflated_length"`
}

// PhysicalBlock 是合成的“物理块”。Present=false 表示该块已被释放，
// 任何指向它的引用都属于悬空引用（去重/释放竞争失效）。
type PhysicalBlock struct {
	ID string `json:"id"`
	// Data 为合成块内容；大窗口块允许为 nil（稀疏块，按确定性公式现算）。
	Data []byte `json:"-"`
	// Sparse 标记大窗口的稀疏合成块：内容由 blockByte 公式给出，不占内存。
	Sparse bool `json:"sparse,omitempty"`
	// BlockSize 是稀疏块的逻辑块长度（普通块取 len(Data)）。
	BlockSize int64 `json:"block_size,omitempty"`
	Present   bool  `json:"present"`
	// RefCount 为合成引用计数。指向 RefCount==0 的 Present 块即为
	// “去重引用失效”：块虽未回收，但映射登记的引用已经不存在。
	RefCount int `json:"ref_count"`
	// Compressed 非空表示该块以压缩形式占用，需用压缩证据校验覆盖。
	Compressed *CompressionInfo `json:"compressed,omitempty"`
}

// Length 返回块可用长度。
func (b *PhysicalBlock) Length() int64 {
	if b.Sparse {
		return b.BlockSize
	}
	return int64(len(b.Data))
}

// Extent 是一条映射：逻辑区间 Log 内 [Log.Start, Log.Start+n) 的字节
// 映射到物理块 BlockID 的 [PhysOff, PhysOff+n)。短分片与整块引用共用此结构，
// 区别只在 Log.Len() 与块长度的关系（短分片只占块的一段）。
type Extent struct {
	Log     Range  `json:"log"`
	BlockID string `json:"block_id"`
	PhysOff int64  `json:"phys_off"`
}

// Translate 把逻辑偏移翻译成块内偏移；越界时 ok=false。
func (e Extent) Translate(logOff int64) (physOff int64, ok bool) {
	if !e.Log.Contains(logOff) {
		return 0, false
	}
	return e.PhysOff + (logOff - e.Log.Start), true
}

// ExtentTable 是一层映射表（“下层表”）。Present=false 模拟表遗失：
// 所有经过该表的解析都只能报 UNPROVEN，绝不能据此宣称已擦除。
type ExtentTable struct {
	ID      string   `json:"id"`
	Present bool     `json:"present"`
	Extents []Extent `json:"extents,omitempty"`
}

// TableRef 是上层索引对下层表的引用，带表覆盖的逻辑区间。
type TableRef struct {
	TableID string `json:"table_id"`
	Cover   Range  `json:"cover"`
}

// IndexGeneration 是一次索引落盘代际。Direct 为本代直接登记的 extent，
// Tables 为指向下层表的引用。两代索引可以指向同一块（COW 共享）。
type IndexGeneration struct {
	ID      string     `json:"id"`
	Direct  []Extent   `json:"direct,omitempty"`
	Tables  []TableRef `json:"tables,omitempty"`
	Comment string     `json:"comment,omitempty"`
}

// Snapshot 是一个模拟快照。Dropped=true 表示保留期已过且已被删除，
// 不再是“仍可读取的副本”；保留期内的快照即使落后于活跃指针也必须纳入复核。
type Snapshot struct {
	ID         string `json:"id"`
	Generation string `json:"generation"`
	Branch     string `json:"branch"`
	// Retained 为保留期内（仍可读）；Dropped 为已过保留期并删除。
	Retained bool   `json:"retained"`
	Dropped  bool   `json:"dropped,omitempty"`
	Written  uint64 `json:"written_seq"`
	Expires  uint64 `json:"expires_seq"`
}

// Reader 是固定在某代索引上的旧读者。Active=false 表示读者已退出，
// 其固定映射不再构成可读副本（但报告中会单列其数量作为审计轨迹）。
type Reader struct {
	ID         string `json:"id"`
	Generation string `json:"generation"`
	Active     bool   `json:"active"`
	// Expired 用于标记“读者已超时退出”，与 Active=false 配合。
	Expired bool `json:"expired,omitempty"`
}

// EraseDirective 是一条“应擦除”的逻辑字节区间指令。
type EraseDirective struct {
	ID      string `json:"id"`
	Range   Range  `json:"range"`
	Comment string `json:"comment,omitempty"`
}

// Catalog 是一整套纯合成映射图。
type Catalog struct {
	Name        string                      `json:"name"`
	BlockSize   int64                       `json:"block_size"`
	LogicalSize int64                       `json:"logical_size"`
	NowSeq      uint64                      `json:"now_seq"`
	Blocks      map[string]*PhysicalBlock   `json:"-"`
	Tables      map[string]*ExtentTable     `json:"-"`
	Generations map[string]*IndexGeneration `json:"-"`
	Snapshots   []Snapshot                  `json:"snapshots"`
	Readers     []Reader                    `json:"readers"`
	// ActiveGeneration 是当前“已切换”的指针；指针未切换的场景里它仍指向旧代。
	ActiveGeneration string           `json:"active_generation"`
	Directives       []EraseDirective `json:"directives"`
}

// Verdict 是单个副本/合并后的三态结论。
type Verdict int

const (
	// StatusNoMapping：该副本在完整证据下确认此处没有映射（可支持“已擦除”）。
	StatusNoMapping Verdict = iota
	// StatusReadable：存在完整、可校验的读取映射，旧字节仍可读出。
	StatusReadable
	// StatusUnproven：证据不足（下层表遗失、悬空/失效引用、压缩覆盖不足等），
	// 按保守原则不得宣称已擦除。
	StatusUnproven
)

func (v Verdict) String() string {
	switch v {
	case StatusReadable:
		return "READABLE"
	case StatusUnproven:
		return "UNPROVEN"
	default:
		return "ERASED"
	}
}

// Reason 说明结论来源，便于报告追溯。
type Reason string

const (
	ReasonDirectExtent   Reason = "direct-extent"
	ReasonChainedTable   Reason = "chained-table"
	ReasonMissingTable   Reason = "missing-lower-table"
	ReasonBlockFreed     Reason = "block-freed"
	ReasonRefInvalid     Reason = "dedup-ref-invalid"
	ReasonCompressionGap Reason = "compressed-coverage-gap"
	ReasonExtentOverflow Reason = "extent-out-of-block"
	ReasonHole           Reason = "logical-hole"
	ReasonNoGeneration   Reason = "generation-not-found"
)
