package sse

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"os"
	"path"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ErrNoRoom is returned by Open when the budget has no room for the
// stream and BudgetOptions.Refuse is set. Open has written nothing: the
// handler answers 503, and a page that opened the stream with retry
// 'error' tries again (live's Serve answers it).
var ErrNoRoom = errors.New("sse: no room in the streams' budget")

// BudgetOptions configure a Budget. The zero value takes half the
// process's memory limit and gives each stream the window its frames
// need, up to 2^19.
type BudgetOptions struct {
	// Limit is the memory, in bytes, that the streams may hold together:
	// their encoders, 32 KiB per stream for the rest of it (its state, its
	// goroutines' stacks, its connection's buffers in net/http), and what
	// Hold books, such as the frames a live hub keeps for its views. Zero
	// takes half the process's memory limit as MemoryLimit finds it:
	// GOMEMLIMIT, else the cgroup's memory.max or memory.high. The other
	// half is for
	// the rest of the app and for the garbage that renders and compression
	// leave between two collections. A process without a memory limit
	// takes half the machine's memory as its limit (Linux's MemTotal), so
	// the streams get a quarter of it: without a limit, every zstd stream
	// would hold the largest tier, about 1.7 MiB, and 2000 of them more
	// than a small server has. Where the machine's memory is not known
	// either, or with a negative Limit, there is no limit: every stream
	// gets the largest tier its options allow, and the budget only counts.
	// BudgetStats.From says where the limit came from.
	Limit int64
	// MinWindow, if set, is the smallest window, as a base 2 logarithm,
	// that a stream's frames need. A stream needs a window that holds its
	// largest write with a sixteenth to spare, so that a frame can refer
	// to the one before. Set MinWindow when frames refer back further, as
	// when a page sends the parts of a view in turn, or one view after
	// another on the same stream.
	MinWindow int
	// MaxWindow is the largest window a stream gets (default 19).
	MaxWindow int
	// Refuse turns away a stream that the budget has no room for: Open
	// returns ErrNoRoom. A stream whose client accepts a coding needs room
	// for 32 KiB and the smallest tier of that coding whose window holds
	// its frame (Options.Frame, which live's Serve sets from the stream's
	// first frames; unset, the smallest tier the stream may take); one
	// that compresses nothing (its client accepts no coding, or
	// Options.NoCompression) for its 32 KiB. That tier is the least the
	// stream then holds: a zstd stream keeps it booked while it has no
	// encoder and moves no lower, a brotli stream takes no window below
	// its frame. A stream whose frames outgrow that window later keeps its
	// tier and sends more bytes a frame until it gets a larger one (zstd
	// once room frees up, brotli on a new connection, Stream.Upgrade); it
	// is never cut off. Without Refuse, a stream without room for a tier
	// goes out uncompressed, which suits small, rare frames, and one that
	// compresses nothing is never turned away. Large and frequent frames
	// are better refused, for pages that open their stream with retry
	// 'error' and so come back: the budget then caps the streams by what
	// they hold, and live's MaxStreams, set high, is only a backstop.
	Refuse bool
}

// Budget shares a memory limit among the streams that open with it
// through Options.Budget, so that a server holds what its memory allows,
// however many tabs are open.
//
// A stream books what it holds from Open to Close: its encoder's tier, and
// 32 KiB for the rest of it. A live hub books the frames it keeps, once
// per view however many streams watch it (Hold). A stream's tier is picked
// at its first write, from the largest write it has made: a tier's window
// must hold that frame with a sixteenth to spare, or a frame cannot refer
// to the one before, and its bytes grow tens of times over. With
// BudgetOptions.Refuse, Open turns away a stream that has no room for a
// window that holds its frame (Options.Frame), and every stream it lets in
// compresses with such a window until it closes, unless its frames
// outgrow it.
//
// A brotli stream takes the smallest window that holds its frame, since a
// larger one sends no fewer bytes: at its quality (4) while the budget
// stays at most half full, else at quality 3, and only when that does not
// fit what is left, quality 3 at 2^16, which compresses each frame alone.
// It keeps its tier until it closes. Open reserves quality 3 at 2^16 for
// it, and a stream that cannot have even that goes out uncompressed. With
// Refuse, Open reserves quality 3 at the window that holds its frame, or
// turns it away, and the stream never takes a window below that. A stream
// that holds less than its frame needs may be asked to open again once
// room frees up (Stream.Upgrade).
//
// A zstd stream takes the largest tier within its fair share (what the
// limit leaves after frames and streams, divided by the streams that
// compress or would) and what is left, down to the smallest window that
// holds its frame, since zstd's bytes keep falling as its window grows. A
// stream whose fair share is below that gets it while what is left holds
// it, then the smallest window, 2^15, and else none: it sends raw blocks
// until room frees up. When a stream finds no room for a window that holds
// its frame, every zstd stream above the fair share of that moment moves
// down at its next write, but not below its frame's window: it ends its
// zstd frame and begins the next with the smaller tier, which costs one
// frame without history. A zstd stream whose window is below its frame
// moves up the same way once room frees up. Close gives the reservation
// back, and so does a zstd stream that hibernates (Stream.Hibernate). With
// Refuse, a zstd stream keeps the smallest tier whose window holds its
// frame booked from Open to Close, while it has no encoder too, and takes
// that tier when nothing larger fits: it moves no lower and never sends
// raw blocks. When the budget turns a stream away, the zstd streams within
// their fair share move down too, to the window that holds their frame,
// until what is left would hold the stream turned away.
//
// The tiers' sizes are the most a stream held at each, after sessions of
// frames of 50 to 230 KB (lith's bench/budget, framesize.csv), rounded up
// to 16 KiB: zstd at its fastest level, brotli at quality 3 and 4. Other
// levels and qualities hold more.
type Budget struct {
	limit                int64  // 0: none
	from                 string // BudgetStats.From
	minWindow, maxWindow int
	refuse               bool
	reopenEvery          time.Duration // the least time between two streams asked to open again

	mu       sync.Mutex
	reserved int64           // tiers, streams and what Hold booked
	held     int64           // booked through Hold
	nopen    int             // open streams
	users    int             // open streams that compress or would
	streams  map[holding]int // open streams by what they hold
	refused  int64
	want     int64 // with Refuse, the room the stream turned away last needed, until one gets in
	reopened int64
	movers   []*mover  // streams a new connection would serve better, oldest first
	asked    time.Time // when a stream was last asked to open again
	timer    *time.Timer
	timerAt  time.Time
	starved  atomic.Int64 // counts the times a stream found no room for its frame's window; changed with mu held
	freed    atomic.Int64 // counts the times room freed up; changed with mu held
	menus    map[menuKey]menuEntry
}

// NewBudget returns a budget for streams to share through Options.Budget.
func NewBudget(o BudgetOptions) *Budget {
	from := "options"
	switch {
	case o.Limit == 0:
		var l int64
		l, from = MemoryLimit()
		o.Limit = l / 2
	case o.Limit < 0:
		from = ""
	}
	if o.MaxWindow <= 0 {
		o.MaxWindow = 19
	}
	return &Budget{
		limit:       max(0, o.Limit),
		from:        from,
		minWindow:   max(0, o.MinWindow),
		maxWindow:   max(o.MinWindow, o.MaxWindow),
		refuse:      o.Refuse,
		reopenEvery: time.Second,
		streams:     map[holding]int{},
	}
}

// BudgetStats describe a budget at one moment.
type BudgetStats struct {
	Limit int64 // bytes, 0 for none
	// From says where Limit came from: "options" (BudgetOptions.Limit or
	// SetLimit), "GOMEMLIMIT", "cgroup", "machine" (a quarter of the
	// machine's memory, for a process without a memory limit), or "" when
	// there is none.
	From string
	// Reserved is what the open streams hold: their tiers, 32 KiB each
	// besides, and Frames.
	Reserved int64
	Frames   int64 // booked through Hold: the frames a live hub keeps, and the encoders its streams share
	// Streams counts the open streams by what they hold: a tier such as
	// "zstd 2^19", "zstd 2^17 low memory" or "br q4 2^18"; "zstd asleep"
	// for zstd streams without an encoder (before their first write,
	// hibernating, sharing a live hub's, or, without Refuse, waiting for
	// room); "identity" for streams that go out uncompressed.
	Streams  map[string]int
	Refused  int64 // streams turned away since NewBudget
	Reopened int64 // streams asked to open again for a better tier (Stream.Upgrade)
}

// Stats reads the budget.
func (b *Budget) Stats() BudgetStats {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := BudgetStats{Limit: b.limit, From: b.from, Reserved: b.reserved, Frames: b.held, Refused: b.refused, Reopened: b.reopened,
		Streams: make(map[string]int, len(b.streams))}
	for h, n := range b.streams {
		s.Streams[h.String()] += n
	}
	return s
}

// SetLimit changes the budget's limit in bytes (0 for none), as when the
// process nears its memory limit. The zstd streams above their fair share
// under the new limit move down at their next write, or, when it leaves no
// room for them, send their frames uncompressed until it does (with
// Refuse, they move no lower than the window that holds their frame, and
// the budget turns new streams away until it has room). Brotli and gzip
// streams keep their tiers until they close.
func (b *Budget) SetLimit(n int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.limit = max(0, n)
	b.from = "options"
	if b.limit == 0 {
		b.from = ""
	}
	b.starved.Add(1)
	b.free()
}

// Hold books n more bytes that the streams hold besides their encoders, or
// gives back -n: a live hub books the newest frame of each view that two
// or more streams watch, its length and 8 KiB, once for all of them. What
// Hold books counts against the limit and leaves the encoders less room,
// but is never refused: once it takes the whole limit, streams go out
// uncompressed, or with Refuse new ones are turned away while those open
// keep the windows that hold their frames.
func (b *Budget) Hold(n int64) {
	if n == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.held += n
	b.reserved += n
	if n < 0 {
		b.free()
	} else if b.limit > 0 && b.reserved > b.limit {
		b.starved.Add(1)
	}
}

// tier is a setting a budget hands out and the heap a stream holds with it.
type tier struct {
	coding  string // "" for none
	window  int    // base 2 logarithm
	lowMem  bool   // zstd's history at its window
	quality int    // brotli's
	heap    int64
}

func (t tier) String() string {
	switch t.coding {
	case Zstd:
		if t.lowMem {
			return fmt.Sprintf("zstd 2^%d low memory", t.window)
		}
		return fmt.Sprintf("zstd 2^%d", t.window)
	case Brotli:
		return fmt.Sprintf("br q%d 2^%d", t.quality, t.window)
	}
	return t.coding
}

// holds reports whether the tier's window holds a frame of n bytes with a
// sixteenth to spare. Measured at 2^18, brotli refers to the frame before
// up to a frame of 99% of the window, and zstd's bytes grow as it fills.
func (t tier) holds(n int) bool { return t.coding != "" && int64(n)*16 <= int64(15)<<t.window }

// as is t with another coding: "" for what a zstd stream books while it
// has no encoder, Zstd for the tier it then takes.
func (t tier) as(coding string) tier {
	t.coding = coding
	return t
}

const kib = 1 << 10

// streamHeap is what a stream holds besides its encoder: a hub's state for
// it, its goroutines' stacks and its connection's buffers in net/http
// (bench/budget/viewcost.csv).
const streamHeap = 32 * kib

// The tiers, largest first: the most a stream held at each after sessions
// of frames of 50, 142 and 230 KB (bench/budget/framesize.csv), rounded up
// to 16 KiB. zstd with its full history holds at least 1.6 MiB at any
// window, so below 2^19 only its low-memory tiers are worth their heap.
var (
	zstdTiers = []tier{
		{coding: Zstd, window: 20, heap: 2768 * kib},
		{coding: Zstd, window: 19, heap: 1744 * kib},
		{coding: Zstd, window: 20, lowMem: true, heap: 1648 * kib},
		{coding: Zstd, window: 19, lowMem: true, heap: 1136 * kib},
		{coding: Zstd, window: 18, lowMem: true, heap: 880 * kib},
		{coding: Zstd, window: 17, lowMem: true, heap: 752 * kib},
		{coding: Zstd, window: 16, lowMem: true, heap: 688 * kib},
		{coding: Zstd, window: 15, lowMem: true, heap: 592 * kib},
	}
	brotliTiers = map[int][]tier{
		3: {
			{coding: Brotli, quality: 3, window: 20, heap: 2640 * kib},
			{coding: Brotli, quality: 3, window: 19, heap: 1616 * kib},
			{coding: Brotli, quality: 3, window: 18, heap: 1104 * kib},
			{coding: Brotli, quality: 3, window: 17, heap: 848 * kib},
			{coding: Brotli, quality: 3, window: 16, heap: 720 * kib},
		},
		4: {
			{coding: Brotli, quality: 4, window: 20, heap: 3152 * kib},
			{coding: Brotli, quality: 4, window: 19, heap: 2128 * kib},
			{coding: Brotli, quality: 4, window: 18, heap: 1616 * kib},
			{coding: Brotli, quality: 4, window: 17, heap: 1360 * kib},
			{coding: Brotli, quality: 4, window: 16, heap: 1232 * kib},
		},
	}
	gzipTier = tier{coding: Gzip, window: 15, heap: 848 * kib}
	// brotliFloor is what Open reserves for a brotli stream until its
	// first write: the least it holds, whatever its frames.
	brotliFloor = brotliTiers[3][4]
)

// menuKey is what menu's answer depends on: the options it reads, whether
// the budget has a limit, and the frame's size class, the least window
// whose tier holds it.
type menuKey struct {
	coding  string
	lowMem  bool
	quality int
	own     int
	limited bool
	class   int
}

type menuEntry struct {
	fit  []tier
	last tier
}

// gzipMenu is gzip's menu, the one tier.
var gzipMenu = []tier{gzipTier}

// menu is menuOf, kept per menuKey, so that a stream's wake builds no
// slices. Callers must not change fit. b.mu is held.
func (b *Budget) menu(coding string, o Options, n int) (fit []tier, last tier) {
	switch coding {
	case Gzip:
		return gzipMenu, tier{}
	case Zstd, Brotli:
	default:
		return nil, tier{}
	}
	k := menuKey{coding: coding, limited: b.limit != 0}
	if coding == Zstd {
		k.lowMem, k.own = o.ZstdLowMemory, o.ZstdWindow
	} else {
		k.quality, k.own = o.BrotliQuality, o.BrotliWindow
	}
	if k.limited {
		for k.class < 40 && int64(n)*16 > int64(15)<<k.class {
			k.class++
		}
	}
	if e, ok := b.menus[k]; ok {
		return e.fit, e.last
	}
	fit, last = b.menuOf(coding, o, n)
	if b.menus == nil || len(b.menus) >= 64 {
		// A few options and sizes make a few keys; this only bounds them.
		b.menus = map[menuKey]menuEntry{}
	}
	b.menus[k] = menuEntry{fit, last}
	return fit, last
}

// menuOf lists the tiers a stream of the coding may get when its largest
// write is n bytes: those whose window holds it, best first, and the last
// resort, the coding's smallest tier, which compresses each frame alone.
// A larger brotli window holds no more of the frame before, so brotli's
// are the window that holds it at the stream's quality, then at 3. When
// no window holds the frame, there are none, and the last resort is all.
// Without a limit, the menu is the largest tier the stream's options allow.
func (b *Budget) menuOf(coding string, o Options, n int) (fit []tier, last tier) {
	var all []tier
	floor, def := 0, 0
	switch coding {
	case Gzip:
		return []tier{gzipTier}, tier{}
	case Zstd:
		floor, def = 15, 19
		for _, t := range zstdTiers {
			if t.lowMem || !o.ZstdLowMemory {
				all = append(all, t)
			}
		}
	case Brotli:
		floor, def = 16, 18
		all = slices.Clone(brotliTiers[4])
		if o.BrotliQuality == 3 {
			all = slices.Clone(brotliTiers[3])
		}
		for i := range all {
			all[i].quality = o.BrotliQuality // other qualities than 3 cost as 4
		}
	default:
		return nil, tier{}
	}
	own := o.ZstdWindow
	if coding == Brotli {
		own = o.BrotliWindow
	}
	if b.limit == 0 {
		// The stream's own window, or its default, so that a budget without
		// a limit changes nothing.
		hi := min(b.maxWindow, cmp.Or(own, def))
		for _, t := range all {
			if t.window <= hi && t.window >= floor {
				return []tier{t}, tier{}
			}
		}
		return nil, tier{}
	}
	hi := min(b.maxWindow, cmp.Or(own, b.maxWindow))
	if hi < floor {
		return nil, tier{}
	}
	w := max(floor, min(b.minWindow, hi))
	for w < hi && int64(n)*16 > int64(15)<<w {
		w++
	}
	for _, t := range all {
		if t.window >= w && t.window <= hi {
			fit = append(fit, t)
		}
	}
	small := all[len(all)-1]
	if coding == Brotli {
		small = brotliFloor
	}
	if len(fit) == 0 || !fit[len(fit)-1].holds(n) {
		return nil, small
	}
	if coding == Brotli {
		fit = fit[len(fit)-1:]
		if fit[0].quality != 3 {
			fit = append(fit, brotliTiers[3][20-w])
		}
	}
	if small.window < w {
		last = small
	}
	return fit, last
}

// least is the smallest tier of the coding whose window holds a frame of n
// bytes, or, when none does, the coding's last resort. With Refuse, Open
// lets a stream in only with room for it, and it is the least the stream
// holds. b.mu is held.
func (b *Budget) least(coding string, o Options, n int) tier {
	fit, last := b.menu(coding, o, n)
	if len(fit) > 0 {
		return fit[len(fit)-1]
	}
	return last
}

// floor is what a zstd stream that holds t, whose largest write is n
// bytes, keeps booked with Refuse while it has no encoder: the least that
// holds its frame, or t when that is smaller, since the stream had room
// for no more when its frames grew. b.mu is held.
func (b *Budget) floor(t tier, o Options, n int) tier {
	f := b.least(Zstd, o, n)
	if t.coding == Zstd && t.heap < f.heap {
		f = t
	}
	return f
}

// share is a stream's fair share of what the limit leaves after frames and
// nopen streams, among users streams. b.mu is held.
func (b *Budget) share(nopen, users int) int64 {
	return (b.limit - b.held - int64(nopen)*streamHeap) / int64(max(1, users))
}

// pickZstd chooses a zstd stream's tier for frames of n bytes: the largest
// that holds them within its fair share and what is left, else the
// smallest that holds them while what is left holds it, else the last
// resort, or none. own is what the stream holds now, which it gives up. A
// budget with Refuse falls back on own, the stream's floor while it has no
// encoder, which it holds anyway, even when Hold has taken the budget past
// its limit. b.mu is held.
func (b *Budget) pickZstd(o Options, n int, own tier) (tier, bool) {
	fit, last := b.menu(Zstd, o, n)
	if b.limit == 0 {
		if len(fit) == 0 {
			return tier{}, false
		}
		return fit[0], true
	}
	left := b.limit - b.reserved + own.heap
	for _, t := range fit {
		if t.heap <= min(left, b.share(b.nopen, b.users)) {
			return t, true
		}
	}
	if len(fit) > 0 && fit[len(fit)-1].heap <= left {
		return fit[len(fit)-1], true
	}
	if len(fit) > 0 {
		b.starved.Add(1)
	}
	if b.refuse && own.heap > 0 {
		return own.as(Zstd), true
	}
	if last.coding != "" && last.heap <= left {
		return last, true
	}
	return tier{}, false
}

// pickBrotli chooses a brotli stream's tier for frames of n bytes: the
// window that holds them at the stream's quality while the budget stays at
// most half full, else at quality 3 while what is left holds it, else the
// last resort (never with Refuse). It gives up own, which the stream
// holds, and keeps it when nothing else fits. b.mu is held.
func (b *Budget) pickBrotli(o Options, n int, own tier) tier {
	fit, last := b.menu(Brotli, o, n)
	used := b.reserved - own.heap
	if len(fit) > 0 && used+fit[0].heap <= b.limit/2 {
		return fit[0]
	}
	for _, t := range slices.Backward(fit) {
		if used+t.heap <= b.limit {
			return t
		}
	}
	if len(fit) > 0 {
		b.starved.Add(1)
	}
	if last.coding != "" && !b.refuse && used+last.heap <= b.limit {
		return last
	}
	return own
}

// holding is what a stream holds, as a key that costs no formatting: its
// tier, or none, asleep or uncompressed.
type holding struct {
	tier   tier
	asleep bool
}

func holdingOf(t tier, coding string) holding {
	if t.coding == "" {
		return holding{asleep: coding == Zstd}
	}
	return holding{tier: t}
}

func (h holding) String() string {
	switch {
	case h.tier.coding != "":
		return h.tier.String()
	case h.asleep:
		return "zstd asleep"
	}
	return "identity"
}

// label names what a stream of the coding holds, for Stats.
func label(t tier, coding string) string { return holdingOf(t, coding).String() }

// open counts a stream that opens with the coding the client accepts, ""
// for none, and reserves 32 KiB for it, and its tier: without a limit the
// largest; with one, gzip's, brotliFloor for a brotli stream until its
// first write picks its tier, and none for a zstd stream, which takes its
// tier at its first write. A stream that would not have room for the
// coding's smallest tier gets none. With Refuse, the budget needs room for
// the least tier that holds the stream's frame (o.Frame): it reserves that
// tier, with no coding for a zstd stream, which is asleep until its first
// write. It refuses a stream without room for it, and a stream of no
// coding that would not have room for its 32 KiB. user reports whether the
// stream counts in the fair share, pick that a brotli stream picks its
// tier at its first write, ok false that the budget refuses it. seen gets
// the count of streams that found no room, for shrink.
func (b *Budget) open(coding string, o Options, seen *int64) (t tier, user, pick, ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	defer func() { *seen = b.starved.Load() }()
	if coding != "" {
		fit, need := b.menu(coding, o, 0)
		if need.coding == "" && len(fit) > 0 {
			need = fit[len(fit)-1]
		}
		if b.refuse {
			need = b.least(coding, o, max(0, o.Frame))
		}
		switch {
		case b.limit == 0 && len(fit) > 0:
			t = fit[0]
		case need.coding == "" || b.limit > 0 && need.heap > b.limit-b.reserved-streamHeap:
			b.starved.Add(1)
			if b.refuse {
				b.refused++
				b.want = need.heap + streamHeap
				return tier{}, false, false, false
			}
		case coding == Brotli && b.refuse:
			t, pick = need, true
		case coding == Brotli:
			t, pick = brotliFloor, true
		case coding == Gzip:
			t = need
		case b.refuse:
			t = need.as("") // zstd, asleep until its first write
		}
		if t.coding != "" || coding == Zstd {
			b.users++
			user = true
		}
	} else if b.refuse && b.limit > 0 && streamHeap > b.limit-b.reserved {
		b.starved.Add(1)
		b.refused++
		b.want = streamHeap
		return tier{}, false, false, false
	}
	b.want = 0
	if t.coding == "" && coding != Zstd {
		coding = ""
	}
	b.nopen++
	b.reserved += streamHeap
	b.hold(t, coding)
	return t, user, pick, true
}

// group picks and books the tier of the encoder that g's streams share, as
// a zstd stream of its own would get it, or, unless start is set, the
// present one while that holds g's frame and the budget wants none smaller.
// When there is no room for one that holds the frame, it keeps a present one
// that is larger than what it would get, even past the limit: its streams
// would each take an encoder instead. A limit below that one ends it.
// With Refuse it is the least that holds the frame, and covered, what the
// budget keeps booked for one of the streams while it has no encoder, pays
// for it: a group never costs a stream its place.
func (b *Budget) group(g *group, start bool, covered int64) (tier, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	book := func(n int64) {
		g.booked += n
		b.held += n
		b.reserved += n
	}
	was := g.booked
	book(-was)
	t := b.least(Zstd, g.opt, g.frame)
	ok := t.coding != ""
	if !b.refuse {
		covered = 0
		t, ok = b.pickZstd(g.opt, g.frame, tier{})
		if (!ok || !t.holds(g.frame)) && g.tier.heap > t.heap && g.tier.heap <= b.limit {
			t, ok = g.tier, true
		}
	}
	g.seen = b.starved.Load()
	if ok && !start && t.heap >= g.tier.heap && g.tier.holds(g.frame) {
		t = g.tier
		covered = t.heap - was
	}
	if ok {
		book(max(0, t.heap-covered))
	}
	if g.booked < was {
		b.free()
	}
	g.freed = b.freed.Load()
	return t, ok
}

// fits reports whether some window holds a frame of n bytes. One that none
// holds says nothing about the window the others need.
func (b *Budget) fits(o Options, n int) bool {
	if b == nil {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	fit, _ := b.menu(Zstd, o, n)
	return b.limit == 0 || len(fit) > 0
}

// first picks the tier of a brotli stream that holds t, what Open
// reserved, at its first write of n bytes.
func (b *Budget) first(t tier, o Options, n int) tier {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limit == 0 {
		return t
	}
	nt := b.pickBrotli(o, n, t)
	b.drop(t, Brotli)
	b.hold(nt, Brotli)
	return nt
}

// wake reserves a tier for a zstd stream without an encoder, which holds
// own, whose largest write is n bytes, if one fits.
func (b *Budget) wake(own tier, o Options, n int, seen *int64) (tier, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	t, ok := b.pickZstd(o, n, own)
	*seen = b.starved.Load()
	if ok {
		b.drop(own, Zstd)
		b.hold(t, Zstd)
	}
	return t, ok
}

// shrink moves a zstd stream that holds t, whose largest write is n bytes,
// down to the largest tier within its fair share that holds that frame,
// when a stream found no room since the stream's last tier (or the limit
// changed) and the share is smaller than t. When the share is below the
// smallest such tier, it moves to that tier while what is left holds it
// (with Refuse, whatever is left), else to the last resort, else to none,
// and from that tier, nowhere. A budget that refuses streams counts the
// one it turned away, which is not open, and moves the stream to the
// smallest tier that holds its frame while what is left would not hold
// what that one needed. It reports the new tier, or false to keep t.
func (b *Budget) shrink(t tier, o Options, n int, seen *int64) (tier, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	*seen = b.starved.Load()
	nopen, users := b.nopen, b.users
	if b.refuse {
		nopen, users = nopen+1, users+1
	}
	share := b.share(nopen, users)
	fit, last := b.menu(Zstd, o, n)
	if b.limit == 0 || len(fit) == 0 {
		return t, false
	}
	nt := t
	if t.heap > share {
		nt = tier{}
		for _, c := range fit {
			if c.heap <= share {
				nt = c
				break
			}
		}
	}
	if f := fit[len(fit)-1]; b.refuse && nt.coding != "" && nt.heap > f.heap && b.limit-b.reserved+t.heap-nt.heap < b.want {
		nt = f
	}
	if nt.coding == "" {
		// The share is below the smallest tier that holds the frame: that
		// tier while what is left holds it, then the last resort, then none.
		if f := fit[len(fit)-1]; f.heap < t.heap {
			b.drop(t, Zstd)
			switch left := b.limit - b.reserved; {
			case f.heap <= left || b.refuse:
				nt = f
			case last.coding != "" && last.heap <= left:
				nt = last
			}
			b.hold(nt, Zstd)
			b.free()
			return nt, true
		}
		return t, false
	}
	if nt.heap >= t.heap {
		return t, false
	}
	// The move lowers what the streams hold, so it does not wait for what
	// is left: after the limit dropped, the streams above their share hold
	// more than the limit until they have all moved.
	b.drop(t, Zstd)
	b.hold(nt, Zstd)
	b.free()
	return nt, true
}

// lift moves a zstd stream that holds t, whose window is below its largest
// write of n bytes, to a tier that holds that frame, when one fits. It
// reports the new tier, or false to keep t.
func (b *Budget) lift(t tier, o Options, n int, seen *int64) (tier, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	*seen = b.freed.Load()
	nt, ok := b.pickZstd(o, n, t)
	if !ok || nt == t || b.shortOf(nt, Zstd, o, n) {
		return t, false
	}
	b.drop(t, Zstd)
	b.hold(nt, Zstd)
	return nt, true
}

// sleep gives back the tier t of a zstd stream that hibernates, whose
// largest write is n bytes, but for its floor with Refuse, and returns
// what the stream then holds.
func (b *Budget) sleep(t tier, o Options, n int) tier {
	b.mu.Lock()
	defer b.mu.Unlock()
	var nt tier
	if b.refuse && b.limit > 0 {
		nt = b.floor(t, o, n).as("")
	}
	b.drop(t, Zstd)
	b.hold(nt, Zstd)
	b.free()
	return nt
}

// close counts out a stream of the coding, "" for none, and gives back its
// tier, and takes its mover, if any, off the list.
func (b *Budget) close(t tier, coding string, user bool, m *mover) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.drop(t, coding)
	b.nopen--
	b.reserved -= streamHeap
	if user {
		b.users--
	}
	if m != nil && m.listed {
		m.listed = false
		b.movers = slices.DeleteFunc(b.movers, func(x *mover) bool { return x == m })
	}
	b.free()
}

// hold and drop count a stream's tier in and out. b.mu is held.
func (b *Budget) hold(t tier, coding string) {
	b.streams[holdingOf(t, coding)]++
	b.reserved += t.heap
}

func (b *Budget) drop(t tier, coding string) {
	k := holdingOf(t, coding)
	if b.streams[k]--; b.streams[k] <= 0 {
		delete(b.streams, k)
	}
	b.reserved -= t.heap
}

// mover is a stream that its budget may ask to open again, by closing ch:
// a brotli stream whose window is below what its frame needs, or one that
// went out uncompressed although its client takes brotli, while a new
// stream would get a window that holds the frame. Its fields are guarded
// by Budget.mu.
type mover struct {
	ch     chan struct{}
	frame  int  // the stream's largest write
	tier   tier // what it holds
	opt    Options
	listed bool      // in Budget.movers
	asked  time.Time // when ch was closed, zero while it is open
}

// update tells the budget what a mover holds and its largest write, and
// lists it among the movers while its window is below what that frame
// needs and some window would hold it.
func (b *Budget) update(m *mover, t tier, frame int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	m.tier, m.frame = t, frame
	want := m.asked.IsZero() && m.frame > 0 && b.shortOf(t, Brotli, m.opt, m.frame)
	switch {
	case want && !m.listed:
		m.listed = true
		b.movers = append(b.movers, m)
		b.promote()
	case !want && m.listed:
		m.listed = false
		b.movers = slices.DeleteFunc(b.movers, func(x *mover) bool { return x == m })
	}
}

// short reports whether a stream of the coding that holds t, whose
// largest write is n bytes, holds a window below what that frame needs,
// or none, while some window would hold it.
func (b *Budget) short(t tier, coding string, o Options, n int) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.shortOf(t, coding, o, n)
}

// shortOf is short with b.mu held.
func (b *Budget) shortOf(t tier, coding string, o Options, n int) bool {
	if b.limit == 0 {
		return false
	}
	fit, _ := b.menu(coding, o, n)
	return len(fit) > 0 && (t.coding == "" || t.window < fit[len(fit)-1].window)
}

// free notes that room freed up, for the zstd streams that wait for it
// and for the movers. b.mu is held.
func (b *Budget) free() {
	b.freed.Add(1)
	b.promote()
}

// promote asks the mover listed first that a new stream would serve with
// a window that holds its frame to open again: at most one every
// reopenEvery. When one could go later, a timer looks again then. b.mu is
// held.
func (b *Budget) promote() {
	if len(b.movers) == 0 || b.limit == 0 {
		return
	}
	now := time.Now()
	var next time.Time
	for i, m := range b.movers {
		fit, _ := b.menu(Brotli, m.opt, m.frame)
		if len(fit) == 0 || b.reserved-m.tier.heap+fit[len(fit)-1].heap > b.limit {
			continue
		}
		if at := b.asked.Add(b.reopenEvery); at.After(now) {
			next = at
			break
		}
		m.listed, m.asked = false, now
		b.movers = slices.Delete(b.movers, i, i+1)
		close(m.ch)
		b.asked = now
		b.reopened++
		next = time.Time{}
		if len(b.movers) > 0 {
			next = now.Add(b.reopenEvery)
		}
		break
	}
	if next.IsZero() || b.timer != nil && !next.Before(b.timerAt) {
		return
	}
	if b.timer != nil {
		b.timer.Stop()
	}
	b.timerAt = next
	b.timer = time.AfterFunc(next.Sub(now), func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.timer = nil
		b.promote()
	})
}

// MemoryLimit is the process's memory limit in bytes, the one a Budget
// takes half of, and where it comes from: GOMEMLIMIT (or
// debug.SetMemoryLimit) when set ("GOMEMLIMIT"), else its cgroup's limit
// ("cgroup"), else half the machine's memory ("machine"), or 0 and "" when
// none is known, as outside Linux. The cgroup's limit is, in cgroup v2,
// the lower of memory.max and memory.high of the process's own group, or
// when that group sets neither, the lowest of those of the groups above
// it; in cgroup v1, the lowest memory.limit_in_bytes from its group up. An
// app can size GOMEMLIMIT and BudgetOptions.Limit from it: lith never
// changes the limit itself, and once the app has set GOMEMLIMIT,
// MemoryLimit reports that.
func MemoryLimit() (limit int64, from string) {
	if l := debug.SetMemoryLimit(-1); l > 0 && l < math.MaxInt64 {
		return l, "GOMEMLIMIT"
	}
	if l := cgroupLimit("/proc/self/cgroup", "/sys/fs/cgroup"); l > 0 {
		return l, "cgroup"
	}
	if l := machineMemory("/proc/meminfo"); l > 0 {
		return l / 2, "machine"
	}
	return 0, ""
}

// machineMemory reads the machine's memory in bytes from meminfo's
// MemTotal (Linux), 0 when it cannot.
func machineMemory(meminfo string) int64 {
	b, err := os.ReadFile(meminfo)
	if err != nil {
		return 0
	}
	for line := range strings.Lines(string(b)) {
		rest, ok := strings.CutPrefix(line, "MemTotal:")
		if !ok {
			continue
		}
		kb, ok := strings.CutSuffix(strings.TrimSpace(rest), " kB")
		if !ok {
			return 0
		}
		n, err := strconv.ParseInt(strings.TrimSpace(kb), 10, 64)
		if err != nil || n <= 0 {
			return 0
		}
		return n << 10
	}
	return 0
}

// cgroupLimit reads the memory limit of the process's cgroup, as
// MemoryLimit describes it, from self (/proc/self/cgroup) and the
// hierarchies mounted at root; 0 for none. Walking up finds a limit set on
// a slice, and on a container's group that a runtime mounts as the root
// while self names its path on the host.
func cgroupLimit(self, root string) int64 {
	b, err := os.ReadFile(self)
	if err != nil {
		return 0
	}
	var unified, v1 string
	var isUnified, isV1 bool
	for line := range strings.Lines(string(b)) {
		f := strings.SplitN(strings.TrimSpace(line), ":", 3)
		switch {
		case len(f) < 3:
		case f[0] == "0" && f[1] == "":
			if !isUnified {
				unified, isUnified = f[2], true
			}
		case slices.Contains(strings.Split(f[1], ","), "memory"):
			v1, isV1 = f[2], true
		}
	}
	v2 := []string{"memory.max", "memory.high"}
	if isUnified {
		if l := lowestLimit(filepath.Join(root, unified), math.MaxInt64, v2); l > 0 {
			return l
		}
		var limit int64
		for dir := path.Clean("/" + unified); dir != "/"; {
			dir = path.Dir(dir)
			limit = lower(limit, lowestLimit(filepath.Join(root, dir), math.MaxInt64, v2))
		}
		if limit > 0 {
			return limit
		}
	}
	if !isV1 {
		return 0
	}
	var limit int64
	for dir := path.Clean("/" + v1); ; dir = path.Dir(dir) {
		limit = lower(limit, lowestLimit(filepath.Join(root, "memory", dir), v1Unlimited-1, []string{"memory.limit_in_bytes"}))
		if dir == "/" {
			return limit
		}
	}
}

// v1Unlimited and above is what cgroup v1 reports for no limit: the most
// pages it counts, in bytes.
const v1Unlimited = 1 << 62

// lowestLimit is the lowest number in dir's files that is above 0 and at
// most ceiling, 0 for none. "max" and a missing file are none.
func lowestLimit(dir string, ceiling int64, files []string) int64 {
	var limit int64
	for _, f := range files {
		b, err := os.ReadFile(filepath.Join(dir, f))
		if err != nil {
			continue
		}
		n, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
		if err == nil && n > 0 && n <= ceiling {
			limit = lower(limit, n)
		}
	}
	return limit
}

// lower is the lower of two limits, 0 being none.
func lower(a, b int64) int64 {
	if a == 0 || b > 0 && b < a {
		return b
	}
	return a
}
