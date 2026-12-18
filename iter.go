package rampsend

import (
	"context"
	"iter"
)

// maxAutoPages stops an auto-paging loop that never ends (e.g. a cursor that repeats).
const maxAutoPages = 10000

type pageFunc[T any] func(ctx context.Context, cursor string, page int) (items []T, next string, more bool, err error)

// Iter walks every item of a paginated list, fetching pages as needed.
//
//	it := client.Emails.ListAutoPaging(ctx, nil)
//	for it.Next() {
//		email := it.Current()
//	}
//	if err := it.Err(); err != nil { ... }
type Iter[T any] struct {
	ctx    context.Context
	fetch  pageFunc[T]
	buf    []T
	cur    T
	cursor string
	page   int
	pages  int
	done   bool
	err    error
	seen   map[string]bool
}

func newIter[T any](ctx context.Context, fetch pageFunc[T]) *Iter[T] {
	return &Iter[T]{ctx: ctx, fetch: fetch, page: 1, seen: map[string]bool{}}
}

// Next advances to the next item. It returns false at the end or on an error.
func (it *Iter[T]) Next() bool {
	for len(it.buf) == 0 {
		if it.done || it.err != nil {
			return false
		}
		if it.pages >= maxAutoPages {
			it.done = true
			return false
		}
		items, next, more, err := it.fetch(it.ctx, it.cursor, it.page)
		it.pages++
		if err != nil {
			it.err = err
			return false
		}
		if len(items) == 0 {
			// An empty page ends the walk even if the server says there is more
			// (guards against a server loop asking for page after empty page).
			it.done = true
			return false
		}
		it.buf = items
		it.page++
		if !more {
			it.done = true
		} else if next != "" {
			if it.seen[next] {
				it.done = true
			}
			it.seen[next] = true
			it.cursor = next
		}
	}
	it.cur, it.buf = it.buf[0], it.buf[1:]
	return true
}

// Current returns the item Next moved to.
func (it *Iter[T]) Current() T { return it.cur }

// Err returns the error that stopped the walk, if any.
func (it *Iter[T]) Err() error { return it.err }

// All returns the items as a range-over-func sequence; the error, if any, comes
// as the last pair.
func (it *Iter[T]) All() iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		for it.Next() {
			if !yield(it.Current(), nil) {
				return
			}
		}
		if it.err != nil {
			var zero T
			yield(zero, it.err)
		}
	}
}
