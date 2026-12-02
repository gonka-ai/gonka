package timeouts

import "container/heap"

// queue is a binary heap whose items record their own position, so remove
// and peek are cheap. An item outside the heap has position -1.
type queue[T any] struct {
	items []T
	less  func(a, b T) bool
	index func(T) *int
}

func newQueue[T any](less func(a, b T) bool, index func(T) *int) *queue[T] {
	return &queue[T]{less: less, index: index}
}

func (q *queue[T]) Len() int           { return len(q.items) }
func (q *queue[T]) Less(i, j int) bool { return q.less(q.items[i], q.items[j]) }

func (q *queue[T]) Swap(i, j int) {
	q.items[i], q.items[j] = q.items[j], q.items[i]
	*q.index(q.items[i]) = i
	*q.index(q.items[j]) = j
}

func (q *queue[T]) Push(value any) {
	item := value.(T)
	*q.index(item) = len(q.items)
	q.items = append(q.items, item)
}

func (q *queue[T]) Pop() any {
	last := len(q.items) - 1
	item := q.items[last]
	var zero T
	q.items[last] = zero
	q.items = q.items[:last]
	*q.index(item) = -1
	return item
}

func (q *queue[T]) len() int { return len(q.items) }

func (q *queue[T]) push(item T) { heap.Push(q, item) }

func (q *queue[T]) pop() T { return heap.Pop(q).(T) }

func (q *queue[T]) peek() (T, bool) {
	if len(q.items) == 0 {
		var zero T
		return zero, false
	}
	return q.items[0], true
}

func (q *queue[T]) remove(item T) {
	if position := *q.index(item); position >= 0 && position < len(q.items) {
		heap.Remove(q, position)
	}
}
