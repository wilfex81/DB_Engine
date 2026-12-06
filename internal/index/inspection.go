package index

import (
	"fmt"

	"github.com/wilfex81/DB_Engine/internal/storage"
	"github.com/wilfex81/DB_Engine/internal/table"
)

// shownKeys is how many keys of a leaf a short description lists.
const shownKeys = 12

// NodeInfo describes one node of the tree, for the inspector
type NodeInfo struct {
	Page     storage.PageID
	Level    int // 0 is the root
	Leaf     bool
	Count    int   // keys in the node
	Min, Max int64 // leaves only: the smallest and the largest key
	// Keys are the separators of an internal node. For the leaf they are its
	// first keys, or all of them in a full description.
	Keys     []int64
	Children []storage.PageID // internal nodes: one more than Keys
	RIDs     []table.RID      // leaves, full description only: the row of each key
	Next     *storage.PageID  // leaves: the leaf to the right
}

func describe(id storage.PageID, level int, p *storage.Page, full bool) (NodeInfo, error) {
	info := NodeInfo{Page: id, Level: level}
	switch p.Kind() {
	case storage.KindLeaf:
		l, err := asLeaf(p)
		if err != nil {
			return info, err
		}
		info.Leaf, info.Count = true, l.count()
		if info.Count > 0 {
			info.Min, info.Max = l.key(0), l.key(info.Count-1)
		}
		for i := 0; i < info.Count && (full || i < shownKeys); i++ {
			info.Keys = append(info.Keys, l.key(i))
			if full {
				info.RIDs = append(info.RIDs, l.rid(i))
			}
		}
		if nx, ok := l.next(); ok {
			info.Next = &nx
		}
	case storage.KindInternal:
		nd, err := asInternal(p)
		if err != nil {
			return info, err
		}
		info.Count = nd.count()
		for i := 0; i < info.Count; i++ {
			info.Keys = append(info.Keys, nd.key(i))
		}
		for i := 0; i <= info.Count; i++ {
			info.Children = append(info.Children, nd.child(i))
		}
	default:
		return info, fmt.Errorf("%w: page %d is not a tree node", ErrCorrupt, id)
	}
	return info, nil
}

// Nodes lists the nodes of the tree, root first and level by level, at most
// limit of them. The bool says that there are more.
func (t *Tree) Nodes(limit int) ([]NodeInfo, bool, error) {
	t.mu.RLock()
	defer t.mu.RUnlock()

	type item struct {
		id    storage.PageID
		level int
	}
	queue := []item{{t.root, 0}}
	var out []NodeInfo
	for len(queue) > 0 {
		if len(out) >= limit {
			return out, true, nil
		}
		it := queue[0]
		queue = queue[1:]

		var info NodeInfo
		err := t.view(it.id, func(p *storage.Page) error {
			var err error
			info, err = describe(it.id, it.level, p, false)
			return err
		})
		if err != nil {
			return nil, false, err
		}
		out = append(out, info)
		for _, c := range info.Children {
			queue = append(queue, item{c, it.level + 1})
		}
	}
	return out, false, nil

}

// Node describes one node in full: every key, and for a leaf every row id.
func (t *Tree) Node(id storage.PageID) (NodeInfo, error) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	var info NodeInfo
	err := t.view(id, func(p *storage.Page) error {
		var err error
		info, err = describe(id, 0, p, true)
		return err
	})
	return info, err
}
