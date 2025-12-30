package proxy

type WeightedRoundRobin[T comparable] struct {
	items           []T
	effectiveWeight []float64
	currentWeight   []float64
	totalWeight     float64
}

// NewWeightedRoundRobin initializes the WRR with weights in [0, 1], sum may be ≤ 1
func NewWeightedRoundRobin[T comparable](items []T, weights []float64) *WeightedRoundRobin[T] {
	if len(items) != len(weights) {
		panic("WeightedRoundRobin: items and weights must match")
	}

	wrr := &WeightedRoundRobin[T]{
		items:           items,
		effectiveWeight: make([]float64, len(weights)),
		currentWeight:   make([]float64, len(weights)),
	}

	for i, w := range weights {
		if w < 0 {
			panic("WeightedRoundRobin: weights must be non-negative")
		}
		wrr.effectiveWeight[i] = w
		wrr.currentWeight[i] = 0
		wrr.totalWeight += w
	}
	return wrr
}

// Next returns the next item based on smooth weighted round robin
func (w *WeightedRoundRobin[T]) Next() T {
	if len(w.items) == 0 {
		var zero T
		return zero
	}

	var bestIndex int = -1

	for i := range w.items {
		w.currentWeight[i] += w.effectiveWeight[i]
		if bestIndex == -1 || w.currentWeight[i] > w.currentWeight[bestIndex] {
			bestIndex = i
		}
	}

	w.currentWeight[bestIndex] -= w.totalWeight
	return w.items[bestIndex]
}

func (w *WeightedRoundRobin[T]) Add(item T, weight float64) {
	if weight < 0 {
		return
	}
	w.items = append(w.items, item)
	w.effectiveWeight = append(w.effectiveWeight, weight)
	w.currentWeight = append(w.currentWeight, 0.0)
	w.totalWeight += weight
}

func (w *WeightedRoundRobin[T]) Remove(target T) {
	for i := range w.items {
		if w.items[i] == target {
			// Adjust total weight
			w.totalWeight -= w.effectiveWeight[i]

			// Remove from all slices
			w.items = append(w.items[:i], w.items[i+1:]...)
			w.effectiveWeight = append(w.effectiveWeight[:i], w.effectiveWeight[i+1:]...)
			w.currentWeight = append(w.currentWeight[:i], w.currentWeight[i+1:]...)
			return
		}
	}
}

func (w *WeightedRoundRobin[T]) Size() int {
	return len(w.items)
}

func (w *WeightedRoundRobin[T]) ContainsItem(item T) bool {
	for _, it := range w.items {
		if it == item {
			return true
		}
	}
	return false
}

func (w *WeightedRoundRobin[T]) GetItems() []T {
	out := make([]T, len(w.items))
	copy(out, w.items)
	return out
}

func (w *WeightedRoundRobin[T]) GetWeights() []float64 {
	out := make([]float64, len(w.effectiveWeight))
	copy(out, w.effectiveWeight)
	return out
}

func (w *WeightedRoundRobin[T]) SetItems(items []T) {
	if len(items) != len(w.effectiveWeight) {
		panic("WeightedRoundRobin: items must match number of weights")
	}
	w.items = make([]T, len(items))
	copy(w.items, items)
	w.currentWeight = make([]float64, len(items))
	w.totalWeight = 0
	for i := range items {
		w.currentWeight[i] = 0
	}
}

func (w *WeightedRoundRobin[T]) SetWeights(weights []float64) {
	if len(weights) != len(w.items) {
		panic("WeightedRoundRobin: weights must match number of items")
	}
	w.effectiveWeight = make([]float64, len(weights))
	w.totalWeight = 0
	for i, v := range weights {
		if v < 0 {
			panic("WeightedRoundRobin: weights must be non-negative")
		}
		w.effectiveWeight[i] = v
		w.totalWeight += v
	}
	// Optionally reset currentWeight
	w.currentWeight = make([]float64, len(weights))
}
