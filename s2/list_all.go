package s2

import (
	"errors"
	"fmt"
	"iter"
)

// listPage is one page of a list call.
type listPage[T any] struct {
	items   []T
	hasMore bool
}

// listAll yields the items of each page in turn, fetching a page only when
// the range needs it. fetch makes one list call starting after startAfter.
// The next page starts after the key of the last item on the page, including
// items that keep leaves out.
func listAll[T any](
	startAfter string,
	fetch func(startAfter string) (listPage[T], error),
	key func(T) string,
	keep func(T) bool,
) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		startAfter := startAfter
		for {
			page, err := fetch(startAfter)
			if err != nil {
				var zero T
				yield(zero, err)
				return
			}
			for _, item := range page.items {
				if keep(item) && !yield(item, nil) {
					return
				}
			}
			if !page.hasMore || len(page.items) == 0 {
				return
			}
			startAfter = key(page.items[len(page.items)-1])
		}
	}
}

// checkPage fails an empty page that says more remain, so a listing cannot end
// early without an error. With checkOrder, it also fails a page whose last key
// is not past the start_after sent for it, so a server that repeats a page
// cannot loop list-all forever.
func checkPage[T any](items []T, hasMore bool, startAfter string, key func(T) string, checkOrder bool) error {
	if len(items) == 0 && hasMore {
		return makeProtocolError(errors.New("empty page with has_more set"), "list page")
	}
	if !checkOrder || len(items) == 0 || startAfter == "" {
		return nil
	}
	if last := key(items[len(items)-1]); last <= startAfter {
		return makeProtocolError(fmt.Errorf("last key %q is not after start_after %q", last, startAfter), "list page")
	}
	return nil
}

func keepAll[T any](T) bool { return true }
