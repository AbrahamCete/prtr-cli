package prtr

import (
	"container/heap"
	"sort"
)

// collector keeps the first `keep` rows of a total order while rows stream past, so memory
// depends on the page requested and not on the size of the file. keep == 0 keeps all rows.
type collector[T any] struct {
	keep  int
	less  func(a, b *T) bool
	rows  []T
	total int
}

func newCollector[T any](page pageRequest, less func(a, b *T) bool) *collector[T] {
	keep := 0
	if page.limit > 0 {
		keep = page.offset + page.limit
	}
	return &collector[T]{keep: keep, less: less}
}

// The heap keeps the worst retained row at the top so that it can be replaced.
func (c *collector[T]) Len() int           { return len(c.rows) }
func (c *collector[T]) Less(i, j int) bool { return c.less(&c.rows[j], &c.rows[i]) }
func (c *collector[T]) Swap(i, j int)      { c.rows[i], c.rows[j] = c.rows[j], c.rows[i] }
func (c *collector[T]) Push(x any)         { c.rows = append(c.rows, x.(T)) }
func (c *collector[T]) Pop() any {
	last := c.rows[len(c.rows)-1]
	c.rows = c.rows[:len(c.rows)-1]
	return last
}

func (c *collector[T]) add(row T) {
	c.total++
	switch {
	case c.keep == 0:
		c.rows = append(c.rows, row)
	case len(c.rows) < c.keep:
		heap.Push(c, row)
	case c.less(&row, &c.rows[0]):
		c.rows[0] = row
		heap.Fix(c, 0)
	}
}

// page sorts the retained rows and cuts the requested page.
func (c *collector[T]) page(req pageRequest) ([]T, Page) {
	sort.Slice(c.rows, func(i, j int) bool { return c.less(&c.rows[i], &c.rows[j]) })
	rows := c.rows[min(req.offset, len(c.rows)):]
	if req.limit > 0 && len(rows) > req.limit {
		rows = rows[:req.limit]
	}
	if rows == nil {
		rows = []T{}
	}
	return rows, Page{
		Total: c.total, Returned: len(rows), Offset: req.offset, Limit: req.limit,
		Truncated: req.offset+len(rows) < c.total,
	}
}

type pageRequest struct{ limit, offset int }

func newPageRequest(limit, offset int) (pageRequest, error) {
	if limit < 0 || limit > MaxLimit {
		return pageRequest{}, &ValidationError{Message: "limit must be between 0 (all rows) and 1000000"}
	}
	if offset < 0 || offset > MaxOffset {
		return pageRequest{}, &ValidationError{Message: "offset must be between 0 and 1000000"}
	}
	return pageRequest{limit: limit, offset: offset}, nil
}
