package main

// Ring es un buffer circular de tamaño fijo para series temporales.
// No es seguro para uso concurrente: el llamador debe protegerlo.
type Ring[T any] struct {
	items []T
	size  int
}

func NewRing[T any](size int) *Ring[T] {
	return &Ring[T]{items: make([]T, 0, size), size: size}
}

func (r *Ring[T]) Push(v T) {
	if len(r.items) == r.size {
		copy(r.items, r.items[1:])
		r.items = r.items[:r.size-1]
	}
	r.items = append(r.items, v)
}

func (r *Ring[T]) Slice() []T {
	out := make([]T, len(r.items))
	copy(out, r.items)
	return out
}
