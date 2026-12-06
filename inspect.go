package dbengine

import (
	"encoding/binary"
	"fmt"
	"strconv"

	"github.com/wilfex81/DB_Engine/internal/buffer"
	"github.com/wilfex81/DB_Engine/internal/catalog"
	"github.com/wilfex81/DB_Engine/internal/index"
	"github.com/wilfex81/DB_Engine/internal/storage"
)

const (
	maxInspectPages = 4000 // the page list is the cut here
	maxTreeNodes    = 600  // and the node list of a tree here
)

// PageInfo is one page, in short.
type PageInfo struct {
	ID       uint32  `json:"id"`
	Kind     string  `json:"kind"`           // heap, meta, leaf, internal, unused or damaged
	Owner    string  `json:"owner"`          // "catalog", "table people", "index people_pkey", or ""
	Entries  int     `json:"entries"`        // live rows of a heap page, keys of a tree node
	Fill     int     `json:"fill"`           // percent of the page that is used
	Next     *uint32 `json:"next,omitempty"` // heap and leaf pages: the next page of the chain
	Resident bool    `json:"resident"`       // the page is in the buffer pool
	Dirty    bool    `json:"dirty"`          // and differs from the file
	Pins     int     `json:"pins"`
	Error    string  `json:"error,omitempty"`
}

// FrameStatus is one frame of the buffer pool.
type FrameStatus struct {
	Frame int    `json:"frame"`
	Used  bool   `json:"used"`
	Page  uint32 `json:"page"`
	Pins  int    `json:"pins"`
	Dirty bool   `json:"dirty"`
}

// RecoveryInfo is what recovery did when the database was opened.
type RecoveryInfo struct {
	Committed  int `json:"committed"`
	Aborted    int `json:"aborted"`
	Unfinished int `json:"unfinished"`
	Redone     int `json:"redone"`
	Undone     int `json:"undone"`
}

// StorageInfo is the state of the file, the pool and the log.
type StorageInfo struct {
	Pages      []PageInfo    `json:"pages"`
	TotalPages int           `json:"totalPages"`
	Truncated  bool          `json:"truncated"` // Pages stops short of TotalPages
	PoolSize   int           `json:"poolSize"`
	Frames     []FrameStatus `json:"frames"`
	LogBytes   int64         `json:"logBytes"`
	LogSynced  uint64        `json:"logSynced"`
	Recovered  RecoveryInfo  `json:"recovered"`
}

// SlotInfo is one slot of a heap page.
type SlotInfo struct {
	Slot    int    `json:"slot"`
	Offset  int    `json:"offset"`
	Length  int    `json:"length"`
	Deleted bool   `json:"deleted"`
	Preview string `json:"preview"` // the first bytes, with unprintable ones as dots
}

// TreeNode is one node of a B+ tree. Keys are text, so that large ones are exact in a browser.
type TreeNode struct {
	Page     uint32   `json:"page"`
	Level    int      `json:"level"`
	Leaf     bool     `json:"leaf"`
	Count    int      `json:"count"`
	Min      string   `json:"min,omitempty"`
	Max      string   `json:"max,omitempty"`
	Keys     []string `json:"keys,omitempty"`
	Children []uint32 `json:"children,omitempty"`
	RIDs     []string `json:"rids,omitempty"`
	Next     *uint32  `json:"next,omitempty"`
}

// PageDetail is one page, in full.
type PageDetail struct {
	PageInfo
	Head  string     `json:"head"` // the first 32 bytes, in hex
	Slots []SlotInfo `json:"slots,omitempty"`
	Node  *TreeNode  `json:"node,omitempty"`
}

// TreeInfo is one index.
type TreeInfo struct {
	Index     string     `json:"index"`
	Table     string     `json:"table"`
	Column    string     `json:"column"`
	Height    int        `json:"height"`
	Keys      int        `json:"keys"`
	Valid     bool       `json:"valid"`
	Problem   string     `json:"problem,omitempty"`
	Nodes     []TreeNode `json:"nodes"`
	Truncated bool       `json:"truncated"`
}

// Storage describes every page, every frame of the pool and the log.
func (s *Session) Storage() (*StorageInfo, error) {
	var out *StorageInfo
	err := s.readLocked(func() (err error) { out, err = s.db.storageLocked(); return })
	return out, err
}

// Page describes one page of the file in full.
func (s *Session) Page(id uint32) (*PageDetail, error) {
	var out *PageDetail
	err := s.readLocked(func() (err error) { out, err = s.db.pageLocked(id); return })
	return out, err
}

// Tree describes an index and its nodes.
func (s *Session) Tree(name string) (*TreeInfo, error) {
	var out *TreeInfo
	err := s.readLocked(func() (err error) { out, err = s.db.treeLocked(name); return })
	return out, err
}

// The same three, for a caller that has no session.
func (db *DB) Storage() (*StorageInfo, error)      { return db.NewSession().Storage() }
func (db *DB) Page(id uint32) (*PageDetail, error) { return db.NewSession().Page(id) }
func (db *DB) Tree(name string) (*TreeInfo, error) { return db.NewSession().Tree(name) }

// readLocked runs fn with the database held for reading. A session that has a
// transaction open already holds it, and must not ask again.
func (s *Session) readLocked(fn func() error) error {
	if s.tx == nil {
		s.db.mu.RLock()
		defer s.db.mu.RUnlock()
	}
	return fn()
}

type frameState struct {
	pins  int
	dirty bool
}

func frameMaps(frames []buffer.FrameInfo) (map[storage.PageID]bool, map[storage.PageID]frameState) {
	resident := map[storage.PageID]bool{}
	states := map[storage.PageID]frameState{}
	for _, f := range frames {
		if f.Used {
			resident[f.Page] = true
			states[f.Page] = frameState{pins: f.Pins, dirty: f.Dirty}
		}
	}
	return resident, states
}

// readPage copies a page. A page that is in the pool is read from there,
// because the pool may hold a newer version. Any other page is read from the
// file, which leaves the pool as it is.
func (db *DB) readPage(id storage.PageID, resident map[storage.PageID]bool) (*storage.Page, error) {
	pg := new(storage.Page)
	if resident[id] {
		p, err := db.pool.Fetch(id)
		if err != nil {
			return nil, err
		}
		*pg = *p
		if err := db.pool.Unpin(id, false); err != nil {
			return nil, err
		}
		return pg, nil
	}
	if err := db.dm.ReadPage(id, pg); err != nil {
		return nil, err
	}
	return pg, nil
}

type pageOwner struct {
	owner string
	kind  string
	ix    *catalog.Index // set for the pages of an index

}

// owners finds out which table or index each page belongs to, by walking the
// heap chains and the trees from the catalog.
func (db *DB) owners(resident map[storage.PageID]bool, total int) map[storage.PageID]pageOwner {
	out := map[storage.PageID]pageOwner{}
	chain := func(first storage.PageID, owner string) {
		id := first
		for steps := 0; steps <= total; steps++ {
			if int(id) >= total {
				return
			}
			if _, seen := out[id]; seen {
				return
			}
			out[id] = pageOwner{owner: owner, kind: "heap"}
			pg, err := db.readPage(id, resident)
			if err != nil {
				return
			}
			next, ok := pg.Next()
			if !ok {
				return
			}
			id = next
		}
	}

	chain(0, "catalog")
	for _, name := range db.cat.Tables() {
		t, ok := db.cat.Table(name)
		if !ok {
			continue
		}
		chain(t.Heap.FirstPage(), "table "+t.Name)
		for _, ix := range t.Indexes() {
			label := "index " + ix.Name
			out[ix.Tree.MetaPage()] = pageOwner{owner: label, kind: "meta", ix: ix}
			nodes, _, err := ix.Tree.Nodes(1 << 30)
			if err != nil {
				continue
			}
			for _, n := range nodes {
				kind := "internal"
				if n.Leaf {
					kind = "leaf"
				}
				out[n.Page] = pageOwner{owner: label, kind: kind, ix: ix}
			}
		}
	}
	return out
}

func percent(n, of int) int {
	if of <= 0 {
		return 0
	}
	return min(100, n*100/of)
}

func nextOf(pg *storage.Page) *uint32 {
	if n, ok := pg.Next(); ok {
		v := uint32(n)
		return &v
	}
	return nil
}

func summarize(id storage.PageID, pg *storage.Page, o pageOwner, owned bool) PageInfo {
	pi := PageInfo{ID: uint32(id), Owner: o.owner}
	if err := pg.Validate(); err != nil {
		pi.Kind, pi.Error = "damaged", err.Error()
		return pi
	}
	switch pg.Kind() {
	case storage.KindLeaf:
		pi.Kind = "leaf"
		pi.Entries = int(binary.LittleEndian.Uint16(pg[0:2]))
		pi.Fill = percent(pi.Entries, index.LeafCapacity)
		pi.Next = nextOf(pg)
	case storage.KindInternal:
		pi.Kind = "internal"
		pi.Entries = int(binary.LittleEndian.Uint16(pg[0:2]))
		pi.Fill = percent(pi.Entries, index.InternalCapacity)
	default:
		pi.Kind = o.kind
		if !owned {
			pi.Kind, pi.Owner = "unused", ""
		}
		for i := 0; i < pg.SlotCount(); i++ {
			if _, err := pg.Get(i); err == nil {
				pi.Entries++
			}
		}
		pi.Fill = percent(storage.PageSize-pg.FreeSpace(), storage.PageSize)
		pi.Next = nextOf(pg)
	}
	return pi
}

func (db *DB) storageLocked() (*StorageInfo, error) {
	if err := db.usable(); err != nil {
		return nil, err
	}
	total := db.dm.NumPages()
	frames := db.pool.Frames()
	resident, states := frameMaps(frames)

	info := &StorageInfo{
		TotalPages: total,
		PoolSize:   len(frames),
		LogBytes:   db.log.Size(),
		LogSynced:  uint64(db.log.SyncedLSN()),
		Recovered: RecoveryInfo{
			Committed: db.recovered.Committed, Aborted: db.recovered.Aborted, Unfinished: db.recovered.Unfinished,
			Redone: db.recovered.Redone, Undone: db.recovered.Undone,
		},
	}
	for _, f := range frames {
		fs := FrameStatus{Frame: int(f.Frame), Used: f.Used}
		if f.Used {
			fs.Page, fs.Pins, fs.Dirty = uint32(f.Page), f.Pins, f.Dirty
		}
		info.Frames = append(info.Frames, fs)
	}

	owners := db.owners(resident, total)
	for i := 0; i < total; i++ {
		if i >= maxInspectPages {
			info.Truncated = true
			break
		}
		id := storage.PageID(i)
		pg, err := db.readPage(id, resident)
		if err != nil {
			info.Pages = append(info.Pages, PageInfo{ID: uint32(i), Kind: "damaged", Error: err.Error()})
			continue
		}
		o, owned := owners[id]
		pi := summarize(id, pg, o, owned)
		if st, ok := states[id]; ok {
			pi.Resident, pi.Dirty, pi.Pins = true, st.dirty, st.pins
		}
		info.Pages = append(info.Pages, pi)
	}
	return info, nil
}

func toTreeNode(n index.NodeInfo) TreeNode {
	t := TreeNode{Page: uint32(n.Page), Level: n.Level, Leaf: n.Leaf, Count: n.Count}
	if n.Leaf && n.Count > 0 {
		t.Min, t.Max = strconv.FormatInt(n.Min, 10), strconv.FormatInt(n.Max, 10)
	}
	for _, k := range n.Keys {
		t.Keys = append(t.Keys, strconv.FormatInt(k, 10))
	}
	for _, c := range n.Children {
		t.Children = append(t.Children, uint32(c))
	}
	for _, r := range n.RIDs {
		t.RIDs = append(t.RIDs, r.String())
	}
	if n.Next != nil {
		v := uint32(*n.Next)
		t.Next = &v
	}
	return t
}

func preview(b []byte) string {
	if len(b) > 48 {
		b = b[:48]
	}
	out := make([]byte, len(b))
	for i, c := range b {
		if c >= 32 && c < 127 {
			out[i] = c
		} else {
			out[i] = '.'
		}
	}
	return string(out)
}

func (db *DB) pageLocked(id uint32) (*PageDetail, error) {
	if err := db.usable(); err != nil {
		return nil, err
	}
	total := db.dm.NumPages()
	if int(id) >= total {
		return nil, fmt.Errorf("dbengine: page %d does not exist, the file has %d pages", id, total)
	}
	resident, states := frameMaps(db.pool.Frames())
	owners := db.owners(resident, total)
	pid := storage.PageID(id)
	pg, err := db.readPage(pid, resident)
	if err != nil {
		return nil, err
	}
	o, owned := owners[pid]
	d := &PageDetail{PageInfo: summarize(pid, pg, o, owned), Head: fmt.Sprintf("% x", pg[:32])}
	if st, ok := states[pid]; ok {
		d.Resident, d.Dirty, d.Pins = true, st.dirty, st.pins
	}
	if d.Error != "" {
		return d, nil
	}

	switch pg.Kind() {
	case storage.KindLeaf, storage.KindInternal:
		if owned && o.ix != nil {
			if n, err := o.ix.Tree.Node(pid); err == nil {
				tn := toTreeNode(n)
				d.Node = &tn
			}
		}
	default:
		for i := 0; i < pg.SlotCount(); i++ {
			s := SlotInfo{
				Slot:   i,
				Offset: int(binary.LittleEndian.Uint16(pg[16+4*i:])),
				Length: int(binary.LittleEndian.Uint16(pg[18+4*i:])),
			}
			if b, err := pg.Get(i); err == nil {
				s.Preview = preview(b)
			} else {
				s.Deleted = true
			}
			d.Slots = append(d.Slots, s)
		}
	}
	return d, nil
}

func (db *DB) treeLocked(name string) (*TreeInfo, error) {
	if err := db.usable(); err != nil {
		return nil, err
	}
	ix, ok := db.cat.Index(name)
	if !ok {
		return nil, fmt.Errorf("dbengine: index %q does not exist", name)
	}
	info := &TreeInfo{Index: ix.Name, Column: ix.Column}
	for _, tn := range db.cat.Tables() {
		if t, ok := db.cat.Table(tn); ok {
			for _, other := range t.Indexes() {
				if other == ix {
					info.Table = t.Name
				}
			}
		}
	}

	var err error
	if info.Height, err = ix.Tree.Height(); err != nil {
		return nil, err
	}
	keys, verr := ix.Tree.Verify()
	info.Keys, info.Valid = keys, verr == nil
	if verr != nil {
		info.Problem = verr.Error()
	}
	nodes, truncated, err := ix.Tree.Nodes(maxTreeNodes)
	if err != nil {
		return nil, err
	}
	info.Truncated = truncated
	for _, n := range nodes {
		info.Nodes = append(info.Nodes, toTreeNode(n))
	}
	return info, nil
}
