package query

// Paginated list tools return an envelope instead of a bare array. A caller that
// cannot see the total has no way to tell "these are all of them" from "this is
// the first page", and no way to ask for the next one.
const (
	colItems      = "items"
	colTotal      = "total"
	colOffset     = "offset"
	colLimit      = "limit"
	colHasMore    = "has_more"
	colNextOffset = "next_offset"
	colSort       = "sort"
)

// page wraps one page of items with the total, the page window and the sort
// order. next_offset is present only when another page follows.
func page[T any](items []T, total, offset, limit int, sort string) map[string]any {
	if items == nil {
		items = []T{}
	}
	result := map[string]any{
		colItems:   items,
		colTotal:   total,
		colOffset:  offset,
		colLimit:   limit,
		colSort:    sort,
		colHasMore: offset+len(items) < total,
	}
	if next := offset + len(items); next < total {
		result[colNextOffset] = next
	}
	return result
}

// PageItems returns the items of a page envelope, for callers that keep the
// original bare-array response.
func PageItems(page map[string]any) any {
	return page[colItems]
}

// pageOffset clamps a caller's offset to a sane value.
func pageOffset(offset int) int {
	return max(offset, 0)
}
