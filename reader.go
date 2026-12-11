package cfb

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

type Reader struct {
	src        io.ReaderAt
	size       int64
	version    uint16
	sectorSize int
	miniCutoff uint64

	fat     []uint32
	miniFat []uint32

	// rootChain holds the sectors of the mini stream, which the root entry
	// owns: streams smaller than miniCutoff keep their content there, in
	// 64-byte mini sectors. It is read through window, a part at a time.
	rootChain chain
	window    miniWindow

	Root *Entry
}

func (r *Reader) Version() int {
	return int(r.version)
}

func (r *Reader) SectorSize() int {
	return r.sectorSize
}

type Entry struct {
	Name  string
	Kind  EntryKind
	CLSID CLSID
	// StateBits holds the application-defined flags of a storage.
	StateBits uint32
	// Created and Modified are the zero Time when the file does not record
	// them, which is always the case for streams.
	Created  time.Time
	Modified time.Time
	// Size is the length in bytes of a stream; it is 0 for storages.
	Size uint64
	// Children holds the entries of a storage, in the format's sort order
	// (shorter names first, then case-insensitively by code unit).
	Children []*Entry

	owner    *Reader
	startSec uint32
}

func (e *Entry) IsStorage() bool {
	return e.Kind == KindStorage
}

func (e *Entry) IsRoot() bool {
	return e.Kind == KindRoot
}

func (e *Entry) Find(name string) *Entry {
	for _, c := range e.Children {
		if strings.EqualFold(c.Name, name) {
			return c
		}
	}
	return nil
}

func (e *Entry) Lookup(path string) *Entry {
	cur := e
	for _, name := range strings.Split(path, "/") {
		if name == "" {
			continue
		}
		if cur = cur.Find(name); cur == nil {
			return nil
		}
	}
	return cur
}

func (e *Entry) Walk(fn func(path string, entry *Entry) error) error {
	return e.walk("", fn)
}

func (e *Entry) walk(prefix string, fn func(path string, entry *Entry) error) error {
	for _, c := range e.Children {
		p := prefix + c.Name
		if err := fn(p, c); err != nil {
			if errors.Is(err, fs.SkipDir) {
				continue
			}
			return err
		}
		// Building the prefix of children costs an allocation, which
		// streams and empty storages can skip.
		if len(c.Children) == 0 {
			continue
		}
		if err := c.walk(p+"/", fn); err != nil {
			return err
		}
	}
	return nil
}

func (e *Entry) Open() (*Stream, error) {
	if e.Kind != KindStream {
		return nil, fmt.Errorf("cfb: %q is a %s, not a stream", e.Name, e.Kind)
	}

	if e.Size > math.MaxInt64 {
		return nil, fmt.Errorf("%w: stream %q has an impossible size", ErrCorrupt, e.Name)
	}

	mini := e.Size < e.owner.miniCutoff
	unit := uint64(e.owner.sectorSize)
	if mini {
		unit = miniSectSize
	}

	// Computed in uint64 so a huge size taken from the file cannot overflow.
	limit := math.MaxInt
	if sectors := (e.Size + unit - 1) / unit; sectors < math.MaxInt {
		limit = int(sectors)
	}

	c, err := e.owner.sectorChain(e.startSec, mini, limit)
	if err != nil {
		return nil, err
	}

	return &Stream{r: e.owner, mini: mini, chain: c, size: int64(e.Size)}, nil
}

func (e *Entry) Bytes() ([]byte, error) {
	s, err := e.Open()
	if err != nil {
		return nil, err
	}

	// The buffer holds the stream, or what its sector chain can hold when
	// the size recorded by a damaged file is larger.
	unit := int64(s.r.sectorSize)
	if s.mini {
		unit = miniSectSize
	}
	size := min(s.size, int64(s.chain.n)*unit)
	buf := make([]byte, size)
	n, err := io.ReadFull(s, buf)
	if err != nil {
		return buf[:n], err
	}
	if size < s.size {
		return buf, io.ErrUnexpectedEOF
	}
	return buf, nil
}

func Open(src io.ReaderAt, size int64) (*Reader, error) {
	head := make([]byte, sectorSize512)
	if err := readFull(src, head, 0); err != nil {
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return nil, fmt.Errorf("%w: short header", ErrNotCompoundFile)
		}
		return nil, fmt.Errorf("cfb: reading header: %w", err)
	}

	if !bytes.Equal(head[:8], magic[:]) {
		return nil, fmt.Errorf("%w: bad signature", ErrNotCompoundFile)
	}

	if byteOrder.Uint16(head[0x1C:]) != 0xFFFE {
		return nil, fmt.Errorf("%w: unexpected byte order mark", ErrCorrupt)
	}

	r := &Reader{src: src, size: size, version: byteOrder.Uint16(head[0x1A:])}
	shift := byteOrder.Uint16(head[0x1E:])
	switch {
	case r.version == 3 && shift == 9:
		r.sectorSize = 512
	case r.version == 4 && shift == 12:
		r.sectorSize = 4096
	default:
		return nil, fmt.Errorf("%w: version %d / sector shift %d", ErrUnsupported, r.version, shift)
	}

	if byteOrder.Uint16(head[0x20:]) != 6 {
		return nil, fmt.Errorf("%w: unexpected mini sector shift", ErrUnsupported)
	}

	fatCount := int(byteOrder.Uint32(head[0x2C:]))
	dirStart := byteOrder.Uint32(head[0x30:])
	r.miniCutoff = uint64(byteOrder.Uint32(head[0x38:]))
	miniFatStart := byteOrder.Uint32(head[0x3C:])
	miniFatCount := int64(byteOrder.Uint32(head[0x40:]))
	difatStart := byteOrder.Uint32(head[0x44:])
	difatCount := int(byteOrder.Uint32(head[0x48:]))

	maxSectors := int(size / int64(r.sectorSize))
	if fatCount < 0 || fatCount > maxSectors || difatCount < 0 || difatCount > maxSectors {
		return nil, fmt.Errorf("%w: sector counts larger than the file itself", ErrCorrupt)
	}

	fatLocators, err := r.collectFatLocators(head, fatCount, difatStart, difatCount, maxSectors)
	if err != nil {
		return nil, err
	}

	// The FAT, the directory and the mini FAT are read a few sectors at a
	// time into buf, and decoded from there. Then buf becomes the window on
	// the mini stream, so it is sized for both at once.
	miniStream := r.miniStreamHint(head, dirStart, miniFatCount)
	buf := tableBuf(nil, max(len(fatLocators)*r.sectorSize, miniStream))
	r.fat = make([]uint32, len(fatLocators)*r.sectorSize/4)
	if err := r.readTable(fatLocators, buf, func(off int, b []byte) {
		decodeU32s(r.fat[off/4:], b)
	}); err != nil {
		return nil, err
	}

	dirChain, err := r.metadataChain(dirStart)
	if err != nil {
		return nil, err
	}
	var miniFatChain []uint32
	if miniFatStart != sectorEndOfChain && miniFatStart != sectorFree {
		if miniFatChain, err = r.metadataChain(miniFatStart); err != nil {
			return nil, err
		}
	}
	buf = tableBuf(buf, max(len(dirChain), len(miniFatChain))*r.sectorSize)

	entries, err := r.readDirectory(dirChain, buf)
	if err != nil {
		return nil, err
	}

	if miniFatChain != nil {
		r.miniFat = make([]uint32, len(miniFatChain)*r.sectorSize/4)
		if err := r.readTable(miniFatChain, buf, func(off int, b []byte) {
			decodeU32s(r.miniFat[off/4:], b)
		}); err != nil {
			return nil, err
		}
	}

	root := &entries[0]
	if root.Size > 0 && root.startSec != sectorEndOfChain {
		c, err := r.sectorChain(root.startSec, false, divRoundUp(int(root.Size), r.sectorSize))
		if err != nil {
			return nil, err
		}

		r.rootChain = c
		// buf is no longer needed: the window takes it, if large enough.
		if want := min(miniWindowSize, c.n*r.sectorSize); len(buf) >= want {
			r.window.buf = buf[:want]
		}
	}
	r.Root = root
	return r, nil
}

// miniStreamHint returns how many bytes of the mini stream the window on it
// will hold: the size the root entry records, in whole sectors, read into
// head ahead of the directory. The mini FAT bounds it, at 16 bytes of mini
// stream per byte of mini FAT, as do the window and the file; that bound
// stands in for it when the root entry cannot be read. The bound alone
// would size the window for a full last mini FAT sector, which in a small
// file is many times its mini stream.
func (r *Reader) miniStreamHint(head []byte, dirStart uint32, miniFatCount int64) int {
	bound := int(min(16*miniFatCount*int64(r.sectorSize), tableBufSize, r.size))
	if bound <= 0 {
		return 0
	}

	root := head[:direntSize]
	if err := r.readAt(dirStart, 0, root); err != nil || EntryKind(root[0x42]) != KindRoot {
		return bound
	}
	if byteOrder.Uint32(root[0x74:]) == sectorEndOfChain {
		return 0
	}
	size := byteOrder.Uint64(root[0x78:])
	if r.version == 3 {
		size &= 0xFFFFFFFF // high 32 bits are undefined pre-v4
	}
	if size >= uint64(bound) {
		return bound
	}
	return min(divRoundUp(int(size), r.sectorSize)*r.sectorSize, bound)
}

func (r *Reader) collectFatLocators(head []byte, fatCount int, difatStart uint32, difatCount, maxSectors int) ([]uint32, error) {
	var out []uint32
	for i := 0; i < headerFatSlots && len(out) < fatCount; i++ {
		out = append(out, byteOrder.Uint32(head[0x4C+4*i:]))
	}
	perSector := r.sectorSize/4 - 1
	s := difatStart
	for n := 0; s != sectorEndOfChain && s != sectorFree && len(out) < fatCount; n++ {
		if n > difatCount || n > maxSectors {
			return nil, fmt.Errorf("%w: DIFAT chain longer than declared", ErrCorrupt)
		}
		sec, err := r.sector(s)
		if err != nil {
			return nil, err
		}
		for i := 0; i < perSector && len(out) < fatCount; i++ {
			out = append(out, byteOrder.Uint32(sec[4*i:]))
		}
		s = byteOrder.Uint32(sec[4*perSector:])
	}
	if len(out) != fatCount {
		return nil, fmt.Errorf("%w: found %d FAT sectors, header declares %d", ErrCorrupt, len(out), fatCount)
	}
	return out, nil
}

// decodeU32s decodes the little-endian 32-bit values in b into dst.
func decodeU32s(dst []uint32, b []byte) {
	for i := range len(b) / 4 {
		dst[i] = byteOrder.Uint32(b[4*i:])
	}
}

// links holds where a directory entry points in the red-black tree the
// directory stores: its siblings and, for a storage, its children.
type links struct {
	left, right, child uint32
}

// readDirectory reads the directory, in sectors dirChain, through buf, and
// returns its entries as a tree under the first, the root. The entries are
// parsed in place, in a block that they all share.
func (r *Reader) readDirectory(dirChain []uint32, buf []byte) ([]Entry, error) {
	entries := make([]Entry, len(dirChain)*r.sectorSize/direntSize)
	tree := make([]links, len(entries))
	if err := r.readTable(dirChain, buf, func(off int, b []byte) {
		r.parseEntries(entries[off/direntSize:], tree[off/direntSize:], b)
	}); err != nil {
		return nil, err
	}
	if len(entries) == 0 || entries[0].Kind != KindRoot {
		return nil, fmt.Errorf("%w: missing root entry", ErrCorrupt)
	}
	if err := buildTree(entries, tree); err != nil {
		return nil, err
	}
	return entries, nil
}

// parseEntries parses the directory entries in b into dst, and where they
// point into tree. Their names share one string.
func (r *Reader) parseEntries(dst []Entry, tree []links, b []byte) {
	var units [32]uint16
	size := 0
	for i := range len(b) / direntSize {
		size += utf8Bound(direntName(b[i*direntSize:], &units))
	}
	var names strings.Builder
	names.Grow(size) // so that no name moves as the next are written

	for i := range len(b) / direntSize {
		d := b[i*direntSize : (i+1)*direntSize]
		e := &dst[i]
		start := names.Len()
		writeUTF16(&names, direntName(d, &units))
		e.Name = names.String()[start:]
		e.Kind = EntryKind(d[0x42])
		tree[i] = links{
			left:  byteOrder.Uint32(d[0x44:]),
			right: byteOrder.Uint32(d[0x48:]),
			child: byteOrder.Uint32(d[0x4C:]),
		}
		copy(e.CLSID[:], d[0x50:0x60])
		e.StateBits = byteOrder.Uint32(d[0x60:])
		e.Created = filetimeToTime(byteOrder.Uint64(d[0x64:]))
		e.Modified = filetimeToTime(byteOrder.Uint64(d[0x6C:]))
		e.startSec = byteOrder.Uint32(d[0x74:])
		if e.Kind == KindStream || e.Kind == KindRoot {
			e.Size = byteOrder.Uint64(d[0x78:])
			if r.version == 3 {
				e.Size &= 0xFFFFFFFF // high 32 bits are undefined pre-v4
			}
		}
		e.owner = r
	}
}

// direntName returns the UTF-16 code units of the name of directory entry
// d, in units.
func direntName(d []byte, units *[32]uint16) []uint16 {
	nameLen := min(int(byteOrder.Uint16(d[0x40:])), 64)
	n := 0
	for ; 2*n+1 < nameLen; n++ {
		u := byteOrder.Uint16(d[2*n:])
		if u == 0 {
			break
		}
		units[n] = u
	}
	return units[:n]
}

// utf8Bound returns at least the length in UTF-8 of the name units hold.
func utf8Bound(units []uint16) int {
	n := 0
	for _, u := range units {
		switch {
		case u < 0x80:
			n++
		case u < 0x800:
			n += 2
		default: // half of a pair takes 3 bytes, the pair 4
			n += 3
		}
	}
	return n
}

// writeUTF16 writes the name units hold to names in UTF-8, decoding them as
// utf16.Decode does: a surrogate not in a pair becomes U+FFFD.
func writeUTF16(names *strings.Builder, units []uint16) {
	for i := 0; i < len(units); i++ {
		u := rune(units[i])
		switch {
		case u < 0x80:
			names.WriteByte(byte(u))
			continue
		case utf16.IsSurrogate(u):
			pair := utf8.RuneError
			if i+1 < len(units) {
				pair = utf16.DecodeRune(u, rune(units[i+1]))
			}
			if u = pair; u != utf8.RuneError {
				i++
			}
		}
		names.WriteRune(u)
	}
}

// buildTree links the entries into a tree under the first, the root, from
// where tree says they point. The children of every storage, in order,
// share one block.
func buildTree(entries []Entry, tree []links) error {
	seen := make([]bool, len(entries))
	seen[0] = true
	// Each entry is the child of one storage, at most, and the root of
	// none, so the block never grows, and the slices of it stay put.
	children := make([]*Entry, 0, len(entries)-1)

	// The storages whose children are still to add, as indexes of entries.
	todo := []uint32{0}

	// add appends the entries of the subtree at id, in order, and notes the
	// storages among them.
	var add func(id uint32) error
	add = func(id uint32) error {
		if id == noChild {
			return nil
		}
		if int(id) >= len(entries) || seen[id] {
			return fmt.Errorf("%w: directory tree is broken or cyclic", ErrCorrupt)
		}
		seen[id] = true
		if err := add(tree[id].left); err != nil {
			return err
		}
		children = append(children, &entries[id])
		if k := entries[id].Kind; k == KindStorage || k == KindRoot {
			todo = append(todo, id)
		}
		return add(tree[id].right)
	}

	for len(todo) > 0 {
		id := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		start := len(children)
		if err := add(tree[id].child); err != nil {
			return err
		}
		if start < len(children) {
			entries[id].Children = children[start:len(children):len(children)]
		}
	}
	return nil
}

func (r *Reader) sector(n uint32) ([]byte, error) {
	buf := make([]byte, r.sectorSize)
	if err := r.readAt(n, 0, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

// metadataChain returns the sectors of the chain from start, for a table
// such as the directory or the mini FAT.
func (r *Reader) metadataChain(start uint32) ([]uint32, error) {
	var chain []uint32
	s := start
	for n := 0; s != sectorEndOfChain; n++ {
		// A chain holding more bytes than the file must revisit a sector.
		if int(s) >= len(r.fat) || n > len(r.fat) || int64(len(chain))*int64(r.sectorSize) >= r.size {
			return nil, fmt.Errorf("%w: sector chain is broken or cyclic", ErrCorrupt)
		}

		chain = append(chain, s)
		s = r.fat[s]
	}
	return chain, nil
}

// tableBufSize bounds the buffer that readTable reads tables through.
const tableBufSize = 32 << 10

// tableBuf returns buf if it can hold size bytes, or tableBufSize if size
// is larger, and a new buffer otherwise.
func tableBuf(buf []byte, size int) []byte {
	if want := min(tableBufSize, size); len(buf) < want {
		return make([]byte, want)
	}
	return buf
}

// readTable reads the sectors listed, in order, a few at a time: fn gets
// each part read and where it starts in the table they form. Each read is
// of consecutive sectors, into buf, which holds at least one sector.
func (r *Reader) readTable(sectors []uint32, buf []byte, fn func(off int, b []byte)) error {
	most := len(buf) / r.sectorSize
	for i := 0; i < len(sectors); {
		run := 1
		for run < most && i+run < len(sectors) && sectors[i+run] == sectors[i]+uint32(run) {
			run++
		}
		b := buf[:run*r.sectorSize]
		if err := r.readAt(sectors[i], 0, b); err != nil {
			return err
		}
		fn(i*r.sectorSize, b)
		i += run
	}
	return nil
}

// readAt reads len(dst) bytes of the file into dst, starting within bytes
// into sector first. Every sector it touches must be in the file.
func (r *Reader) readAt(first uint32, within int, dst []byte) error {
	if len(dst) == 0 {
		return nil
	}
	off, err := r.fileOffset(first, within, len(dst))
	if err != nil {
		return err
	}
	if err := readFull(r.src, dst, off); err != nil {
		return fmt.Errorf("cfb: reading sector %d: %w", first, err)
	}
	return nil
}

// fileOffset returns where the file holds the byte within bytes into sector
// first. Every sector the n bytes from there touch must be in the file.
func (r *Reader) fileOffset(first uint32, within, n int) (int64, error) {
	last := uint64(first) + uint64(divRoundUp(within+n, r.sectorSize)) - 1
	if last > sectorMaxRegular {
		return 0, fmt.Errorf("%w: sector number %#x is a reserved value", ErrCorrupt, last)
	}

	if (int64(last)+2)*int64(r.sectorSize) > r.size {
		return 0, fmt.Errorf("%w: sector %d is beyond the end of the file", ErrCorrupt, last)
	}

	return (int64(first)+1)*int64(r.sectorSize) + int64(within), nil
}

// readFull reads len(p) bytes of src at off. A read of all of them may
// come with io.EOF when it ends at the end of src, which io.ReaderAt
// allows.
func readFull(src io.ReaderAt, p []byte, off int64) error {
	n, err := src.ReadAt(p, off)
	switch {
	case n == len(p) && (err == nil || err == io.EOF):
		return nil
	case err == nil: // a short read without an error breaks io.ReaderAt's contract
		return io.ErrUnexpectedEOF
	}
	return err
}

// chain holds the sectors of a stream, in order. Streams are usually
// stored in consecutive sectors, which only need the first one and their
// number; the others are listed.
type chain struct {
	first uint32   // the first sector, when list is nil
	n     int      // how many sectors there are
	list  []uint32 // the sectors, unless they are consecutive
}

// at returns the i-th sector of the chain.
func (c *chain) at(i int) uint32 {
	if c.list == nil {
		return c.first + uint32(i)
	}
	return c.list[i]
}

// run returns how many sectors of the chain, from the i-th and at most
// limit, follow one another in the file.
func (c *chain) run(i, limit int) int {
	if c.list == nil {
		return min(limit, c.n-i)
	}
	n := 1
	for n < limit && i+n < len(c.list) && c.list[i+n] == c.list[i]+uint32(n) {
		n++
	}
	return n
}

func (r *Reader) sectorChain(start uint32, mini bool, limit int) (chain, error) {
	fat := r.fat
	if mini {
		fat = r.miniFat
	}

	// A chain longer than the table, or than the file has sectors, must
	// revisit a sector.
	maxLen := len(fat)
	if !mini {
		maxLen = min(maxLen, int(r.size/int64(r.sectorSize)))
	}

	c := chain{first: start}
	for s := start; s != sectorEndOfChain && c.n < limit; c.n++ {
		if int(s) >= len(fat) || c.n > maxLen {
			return chain{}, fmt.Errorf("%w: sector chain is broken or cyclic", ErrCorrupt)
		}
		if c.list == nil && s != start+uint32(c.n) {
			// From the first gap on, the sectors are listed. The list
			// cannot outgrow either bound, so sizing it up front saves the
			// copies of growing it, without trusting a size read from the
			// file.
			c.list = make([]uint32, c.n, min(limit, maxLen+1))
			for i := range c.list {
				c.list[i] = start + uint32(i)
			}
		}
		if c.list != nil {
			c.list = append(c.list, s)
		}
		s = fat[s]
	}

	// A chain that revisits a sector loops, repeating its sectors until the
	// size of the stream runs out. Consecutive sectors cannot repeat, so
	// only listed ones are checked. What the chain links to past the size of
	// the stream is not read, and not checked either.
	if c.list != nil && !distinct(c.list) {
		return chain{}, fmt.Errorf("%w: sector chain loops", ErrCorrupt)
	}
	return c, nil
}

// distinct reports whether the sectors listed all differ. It takes a bit
// per sector in the range they span: at most one per entry of the table
// they come from, a 32nd of the table's own size, and none from the heap
// for a range of up to 512 sectors.
func distinct(list []uint32) bool {
	lo, hi := list[0], list[0]
	for _, s := range list[1:] {
		lo, hi = min(lo, s), max(hi, s)
	}
	span := int(hi-lo) + 1
	if span < len(list) {
		return false // more sectors than the range holds
	}

	var small [8]uint64
	seen := small[:]
	if words := divRoundUp(span, 64); words > len(small) {
		seen = make([]uint64, words)
	}
	for _, s := range list {
		i := s - lo
		bit := uint64(1) << (i % 64)
		if seen[i/64]&bit != 0 {
			return false
		}
		seen[i/64] |= bit
	}
	return true
}

// Stream reads the content of a stream entry. It implements [io.Reader],
// [io.ReaderAt] and [io.Seeker], fetching sectors on demand.
//
// A Stream is not safe for concurrent use; open one per goroutine.
type Stream struct {
	r     *Reader
	mini  bool
	chain chain
	size  int64
	pos   int64

	// bufs is allocated on the first read that needs it. Streams in the
	// mini stream never do: the Reader's window serves them.
	bufs *streamBufs
}

// streamBufs holds the buffers of a Stream in regular sectors, kept for its
// next reads.
type streamBufs struct {
	// sec holds the sector of the file that the last small read came from,
	// so a run of small reads costs one read of the file per sector. span
	// is the part of sec that holds the stream from offset spanOff.
	sec     []byte
	span    []byte
	spanOff int64

	gather *gatherBufs // allocated on the first gathered read
}

// buffers returns the stream's buffers, allocating them on first use.
func (s *Stream) buffers() *streamBufs {
	if s.bufs == nil {
		s.bufs = &streamBufs{}
	}
	return s.bufs
}

func (s *Stream) Size() int64 {
	return s.size
}

// FileOffset returns where byte off of the stream lies in the file the
// Reader reads, for callers that change it in place. The bytes of a stream
// follow one another in the file only within one of its sectors: of the
// file's sector size for a stream in regular sectors, of 64 bytes for one
// in the mini stream. Map each byte, or each sector, on its own.
//
// It reports an error for an offset outside the stream, and wraps
// [ErrCorrupt] when the file does not hold that byte, as when the stream's
// sector chain is shorter than its size.
//
// What the Reader has read before the file changes may stay in its
// buffers: open the file again to read the change.
func (s *Stream) FileOffset(off int64) (int64, error) {
	if off < 0 || off >= s.size {
		return 0, fmt.Errorf("cfb: offset %d is outside the stream of %d bytes", off, s.size)
	}

	r := s.r
	unit := int64(r.sectorSize)
	if s.mini {
		unit = miniSectSize
	}
	if off/unit >= int64(s.chain.n) {
		return 0, fmt.Errorf("%w: offset %d is past the sector chain of the stream", ErrCorrupt, off)
	}
	sec, within := s.chain.at(int(off/unit)), int(off%unit)

	// A mini sector lies in the mini stream, itself in regular sectors.
	if s.mini {
		pos := int64(sec)*miniSectSize + int64(within)
		ss := int64(r.sectorSize)
		if pos/ss >= int64(r.rootChain.n) {
			return 0, fmt.Errorf("%w: mini sector %d is beyond the mini stream container", ErrCorrupt, sec)
		}
		sec, within = r.rootChain.at(int(pos/ss)), int(pos%ss)
	}
	return r.fileOffset(sec, within, 1)
}

// ReadAt implements io.ReaderAt.
func (s *Stream) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("cfb: negative read offset")
	}

	if off >= s.size {
		return 0, io.EOF
	}

	want := len(p)
	if int64(want) > s.size-off {
		p = p[:s.size-off]
	}

	// In a regular stream, a read of a sector or more, or of the rest of
	// the stream, goes straight into p; smaller ones go through a sector
	// buffer. A small stream is always read through the Reader's mini
	// stream window.
	direct := want >= s.r.sectorSize || int64(len(p)) == s.size-off

	n := 0
	for n < len(p) {
		var k int
		var err error
		if s.mini {
			k, err = s.readMini(p[n:], off+int64(n))
		} else {
			k, err = s.readRegular(p[n:], off+int64(n), direct)
		}
		n += k
		if err != nil {
			return n, err
		}
	}
	if n < want {
		return n, io.EOF
	}
	return n, nil
}

// readRegular reads the start of p from offset off of a stream stored in
// regular sectors: as many bytes as follow one another in the file.
func (s *Stream) readRegular(p []byte, off int64, direct bool) (int, error) {
	if b := s.bufs; b != nil {
		if rel := off - b.spanOff; rel >= 0 && rel < int64(len(b.span)) {
			return copy(p, b.span[rel:]), nil
		}
	}

	ss := s.r.sectorSize
	i := int(off / int64(ss))
	if i >= s.chain.n {
		return 0, io.ErrUnexpectedEOF
	}
	within := int(off % int64(ss))
	if direct {
		run := s.chain.run(i, divRoundUp(within+len(p), ss))
		k := min(len(p), run*ss-within)
		if within == 0 && k < len(p) && len(p) >= 2*ss {
			// Whole sectors, not all consecutive.
			k = min(len(p)/ss, s.chain.n-i)
			if err := s.readScattered(i, k, p[:k*ss]); err != nil {
				return 0, err
			}
			return k * ss, nil
		}
		if err := s.r.readAt(s.chain.at(i), within, p[:k]); err != nil {
			return 0, err
		}
		return k, nil
	}

	b := s.buffers()
	if b.sec == nil {
		b.sec = make([]byte, ss)
	}
	// A failed read leaves the buffer partly overwritten.
	b.span = nil
	if err := s.r.readAt(s.chain.at(i), 0, b.sec); err != nil {
		return 0, err
	}
	start := off - int64(within)
	b.span, b.spanOff = b.sec[:min(int64(ss), s.size-start)], start
	return copy(p, b.span[within:]), nil
}

// Sectors that are not consecutive in the file cost a read each, unless
// several of them lie close together: then the part of the file holding
// them is read at once, and each copied into place.
const (
	gatherBlock   = 64 << 10 // the part of the file sectors are sorted by
	gatherRun     = 8 << 10  // runs this long are read straight into place
	gatherDensity = 4        // the most read per byte wanted
)

// gatherBufs holds what readScattered needs, kept for the stream's next
// reads.
type gatherBufs struct {
	buf    []byte   // a block of the file, and the end of a run past it
	counts []uint32 // runs per block, then where each block's runs end in order
	order  []uint32 // the runs, sorted by block
}

// readScattered reads count sectors of the stream, from the i-th, into
// dst. Runs of gatherRun bytes or more are read straight into place. The
// shorter ones are sorted by the block of the file they start in, and
// readBlock reads those of each block.
func (s *Stream) readScattered(i, count int, dst []byte) error {
	ss := s.r.sectorSize
	per := uint32(gatherBlock / ss)

	runs, lo, hi := 0, uint32(math.MaxUint32), uint32(0)
	for k := 0; k < count; {
		sec, run := s.chain.at(i+k), s.chain.run(i+k, count-k)
		if run*ss >= gatherRun {
			if err := s.r.readAt(sec, 0, dst[k*ss:(k+run)*ss]); err != nil {
				return err
			}
		} else {
			runs++
			lo, hi = min(lo, sec), max(hi, sec)
		}
		k += run
	}

	// A counting sort, which takes a counter per block: worth it only when
	// the runs are not too spread out for blocks to hold several.
	base := lo / per
	blocks := int(hi/per-base) + 1
	if runs < 2 || blocks > runs {
		for k := 0; k < count; {
			sec, run := s.chain.at(i+k), s.chain.run(i+k, count-k)
			if run*ss < gatherRun {
				if err := s.r.readAt(sec, 0, dst[k*ss:(k+run)*ss]); err != nil {
					return err
				}
			}
			k += run
		}
		return nil
	}

	b := s.buffers()
	if b.gather == nil {
		b.gather = &gatherBufs{buf: make([]byte, gatherBlock+gatherRun)}
	}
	g := b.gather
	g.counts = slices.Grow(g.counts[:0], blocks+1)[:blocks+1]
	clear(g.counts)
	g.order = slices.Grow(g.order[:0], runs)[:runs]
	for pass := range 2 {
		for k := 0; k < count; {
			sec, run := s.chain.at(i+k), s.chain.run(i+k, count-k)
			if run*ss < gatherRun {
				b := sec/per - base
				if pass == 0 {
					g.counts[b+1]++
				} else {
					g.order[g.counts[b]] = uint32(k)
					g.counts[b]++
				}
			}
			k += run
		}
		if pass == 0 {
			for b := range blocks {
				g.counts[b+1] += g.counts[b]
			}
		}
	}

	start := uint32(0)
	for _, end := range g.counts[:blocks] {
		if err := s.readBlock(i, count, g.order[start:end], dst); err != nil {
			return err
		}
		start = end
	}
	return nil
}

// readBlock reads the runs of sectors that start at the offsets ks from
// the i-th of the stream, all in the same block of the file, into dst. It
// reads the part of the file they span at once when it is at most
// gatherDensity times their size, and each run on its own otherwise.
func (s *Stream) readBlock(i, count int, ks []uint32, dst []byte) error {
	ss := s.r.sectorSize
	lo, hi, size := uint32(math.MaxUint32), uint32(0), 0
	for _, k := range ks {
		sec, run := s.chain.at(i+int(k)), s.chain.run(i+int(k), count-int(k))
		lo, hi, size = min(lo, sec), max(hi, sec+uint32(run)-1), size+run
	}

	span := int(hi-lo) + 1
	if len(ks) == 1 || span > gatherDensity*size {
		for _, k := range ks {
			k := int(k)
			sec, run := s.chain.at(i+k), s.chain.run(i+k, count-k)
			if err := s.r.readAt(sec, 0, dst[k*ss:(k+run)*ss]); err != nil {
				return err
			}
		}
		return nil
	}

	buf := s.bufs.gather.buf[:span*ss]
	if err := s.r.readAt(lo, 0, buf); err != nil {
		return err
	}
	for _, k := range ks {
		k := int(k)
		sec, run := s.chain.at(i+k), s.chain.run(i+k, count-k)
		copy(dst[k*ss:(k+run)*ss], buf[int(sec-lo)*ss:])
	}
	return nil
}

// readMini reads the start of p from offset off of a stream stored in mini
// sectors: as many bytes as follow one another in the mini stream, up to
// the end of the window that holds them.
func (s *Stream) readMini(p []byte, off int64) (int, error) {
	i := int(off / miniSectSize)
	if i >= s.chain.n {
		return 0, io.ErrUnexpectedEOF
	}
	within := int(off % miniSectSize)
	run := s.chain.run(i, divRoundUp(within+len(p), miniSectSize))
	k := min(len(p), run*miniSectSize-within)
	return s.r.readMini(p[:k], s.chain.at(i), within)
}

// miniWindowSize bounds the part of the mini stream that a Reader holds in
// memory. It is a multiple of both sector sizes.
const miniWindowSize = 32 << 10

// miniWindow holds part of the mini stream, for all of a Reader's streams:
// small streams lie next to one another there, so reading them in turn
// costs one read of the file per window rather than one per stream.
type miniWindow struct {
	mu  sync.Mutex
	buf []byte // allocated on first use
	off int64  // where buf starts in the mini stream
	n   int    // how much of buf holds the mini stream
}

// readMini reads the start of p from the mini stream, within bytes into
// mini sector sec, up to the end of the window that holds them.
func (r *Reader) readMini(p []byte, sec uint32, within int) (int, error) {
	pos := int64(sec)*miniSectSize + int64(within)
	end := int64(r.rootChain.n) * int64(r.sectorSize)
	if pos >= end {
		return 0, fmt.Errorf("%w: mini sector %d is beyond the mini stream container", ErrCorrupt, sec)
	}

	w := &r.window
	w.mu.Lock()
	defer w.mu.Unlock()
	if pos < w.off || pos >= w.off+int64(w.n) {
		if w.buf == nil {
			w.buf = make([]byte, min(miniWindowSize, end))
		}
		if err := r.fillWindow(pos-pos%miniWindowSize, end); err != nil {
			return 0, err
		}
	}
	return copy(p, w.buf[pos-w.off:w.n]), nil
}

// fillWindow reads the mini stream from offset from, which is a multiple
// of miniWindowSize, into the window: up to its size or to end, where the
// mini stream ends.
func (r *Reader) fillWindow(from, end int64) error {
	w := &r.window
	w.n = 0 // A failed read leaves the buffer partly overwritten.
	n := int(min(int64(len(w.buf)), end-from))
	ss := r.sectorSize
	for done := 0; done < n; {
		i := int((from + int64(done)) / int64(ss))
		k := min(n-done, r.rootChain.run(i, divRoundUp(n-done, ss))*ss)
		if err := r.readAt(r.rootChain.at(i), 0, w.buf[done:done+k]); err != nil {
			return err
		}
		done += k
	}
	w.off, w.n = from, n
	return nil
}

// Read implements io.Reader, advancing the stream's cursor.
func (s *Stream) Read(p []byte) (int, error) {
	n, err := s.ReadAt(p, s.pos)
	s.pos += int64(n)
	if err == io.EOF && n > 0 {
		err = nil
	}
	return n, err
}

// Seek implements io.Seeker.
func (s *Stream) Seek(offset int64, whence int) (int64, error) {
	var pos int64
	switch whence {
	case io.SeekStart:
		pos = offset
	case io.SeekCurrent:
		pos = s.pos + offset
	case io.SeekEnd:
		pos = s.size + offset
	default:
		return 0, fmt.Errorf("cfb: invalid whence")
	}
	if pos < 0 {
		return 0, fmt.Errorf("cfb: negative seek position")
	}
	s.pos = pos
	return pos, nil
}
