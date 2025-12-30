package proxy

type RoundRobin[T comparable] struct {
	items []T
	index int
}

func NewRoundRobin[T comparable](items []T) *RoundRobin[T] {
	return &RoundRobin[T]{items: items, index: 0}
}

func (rr *RoundRobin[T]) Next() *T {
	if len(rr.items) == 0 {
		return nil
	}

	item := &rr.items[rr.index]
	rr.index = (rr.index + 1) % len(rr.items)
	return item
}

func (rr *RoundRobin[T]) Add(item T) {
	rr.items = append(rr.items, item)
}

func (rr *RoundRobin[T]) Remove(item T) {
	pos := -1
	for i, v := range rr.items {
		if v == item {
			pos = i
			break
		}
	}

	if pos == -1 {
		return // not found
	}

	rr.items = append(rr.items[:pos], rr.items[pos+1:]...)

	if pos < rr.index {
		rr.index--
	}
	if rr.index >= len(rr.items) {
		rr.index = 0
	}
}

func (rr *RoundRobin[T]) Size() int {
	return len(rr.items)
}

func (rr *RoundRobin[T]) ContainsItem(item T) bool {
	for _, v := range rr.items {
		if v == item {
			return true
		}
	}
	return false
}

func (rr *RoundRobin[T]) GetItems() []T {
	return rr.items
}
