package events

// ScanAll makes st's Since lookups scan from the compacted position on
// every call, as they did before they kept marks.
func ScanAll(st *Store) { st.scanAll = true }

// SetPageBytes sets how much event data a page reads, until undo.
func SetPageBytes(n int) (undo func()) {
	old := pageBytes
	pageBytes = n
	return func() { pageBytes = old }
}
