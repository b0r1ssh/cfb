package cfb

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unicode/utf16"
)

func TestOpenRejectsGarbage(t *testing.T) {
	t.Parallel()

	_, err := Open(bytes.NewReader(make([]byte, 512)), 512)
	if err == nil {
		t.Fatal("expected an error for a non-CFB file")
	}
}

func TestOpenRejectsShortHeader(t *testing.T) {
	t.Parallel()

	short := make([]byte, 100) // shorter than one 512-byte sector
	if _, err := Open(bytes.NewReader(short), int64(len(short))); err == nil {
		t.Fatal("expected an error for a file shorter than one header sector")
	}
}

func TestOpenHeaderValidation(t *testing.T) {
	t.Parallel()

	base := minimalValidFile(t)

	cases := []struct {
		name  string
		patch func(b []byte)
	}{
		{"bad signature", func(b []byte) { b[0] = 0x00 }},
		{"bad byte order mark", func(b []byte) { byteOrder.PutUint16(b[0x1C:], 0) }},
		{"unsupported version/shift combination", func(b []byte) { byteOrder.PutUint16(b[0x1E:], 10) }},
		{"bad mini sector shift", func(b []byte) { byteOrder.PutUint16(b[0x20:], 5) }},
		{"FAT sector count beyond the file size", func(b []byte) { byteOrder.PutUint32(b[0x2C:], 0xFFFFFFF0) }},
		{"DIFAT sector count beyond the file size", func(b []byte) { byteOrder.PutUint32(b[0x48:], 0xFFFFFFF0) }},
		{"missing root entry", func(b []byte) {
			dirStart := byteOrder.Uint32(b[0x30:])
			off := (int64(dirStart) + 1) * sectorSize512
			b[off+0x42] = byte(KindStorage) // first directory entry must be the root
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			b := append([]byte(nil), base...)
			c.patch(b)
			if _, err := Open(bytes.NewReader(b), int64(len(b))); err == nil {
				t.Fatalf("expected Open to reject a file with: %s", c.name)
			}
		})
	}
}

func TestCollectFatLocatorsRejectsChainLongerThanDeclared(t *testing.T) {
	t.Parallel()

	const perSector = sectorSize512/4 - 1           // 127 locators per DIFAT sector
	const fatCount = headerFatSlots + perSector + 1 // more than one full DIFAT sector can declare

	buf := make([]byte, fatCount*sectorSize512) // big enough that the size bound itself passes
	copy(buf[:8], magic[:])
	byteOrder.PutUint16(buf[0x1A:], 3)      // version 3
	byteOrder.PutUint16(buf[0x1C:], 0xFFFE) // byte order mark
	byteOrder.PutUint16(buf[0x1E:], 9)      // sector shift -> 512-byte sectors
	byteOrder.PutUint16(buf[0x20:], 6)      // mini sector shift
	byteOrder.PutUint32(buf[0x2C:], uint32(fatCount))
	byteOrder.PutUint32(buf[0x44:], 0) // DIFAT chain starts at sector 0
	byteOrder.PutUint32(buf[0x48:], 0) // zero DIFAT sectors

	sec0 := buf[sectorSize512 : 2*sectorSize512]
	byteOrder.PutUint32(sec0[sectorSize512-4:], 1)

	if _, err := Open(bytes.NewReader(buf), int64(len(buf))); err == nil {
		t.Fatal("expected Open to reject a DIFAT chain longer than declared")
	}
}

func TestReadMetadataChainDetectsCycle(t *testing.T) {
	t.Parallel()

	buf := minimalValidFile(t)
	head := buf[:sectorSize512]
	dirStart := byteOrder.Uint32(head[0x30:])
	fatStart := byteOrder.Uint32(head[0x4C:]) // first FAT sector, from the header's inline locators

	fatSectorOffset := (int64(fatStart) + 1) * sectorSize512
	entryOffset := fatSectorOffset + int64(dirStart)*4
	byteOrder.PutUint32(buf[entryOffset:], dirStart) // point the dir chain back at itself

	if _, err := Open(bytes.NewReader(buf), int64(len(buf))); err == nil {
		t.Fatal("expected Open to detect the cyclic directory chain")
	}
}

func TestSectorChainDetectsCycle(t *testing.T) {
	t.Parallel()

	root := NewRoot()
	data := payload(5000, 9) // large enough to need several regular sectors
	if err := root.AddStream("Data", data); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	if _, err := root.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	raw := buf.Bytes()

	r, err := Open(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	startSec := r.Root.Find("Data").startSec

	head := raw[:sectorSize512]
	fatStart := byteOrder.Uint32(head[0x4C:])
	fatSectorOffset := (int64(fatStart) + 1) * sectorSize512
	entryOffset := fatSectorOffset + int64(startSec)*4

	corrupted := append([]byte(nil), raw...)
	byteOrder.PutUint32(corrupted[entryOffset:], 0xFFFFFFF0)

	r2, err := Open(bytes.NewReader(corrupted), int64(len(corrupted)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r2.Root.Find("Data").Open(); err == nil {
		t.Fatal("expected Entry.Open to detect the broken FAT chain")
	}
}

// A sector chain that revisits a sector before the size of its stream runs
// out loops: opening the stream reports it, rather than read the same
// sectors again. What the chain links to past that size is not read.
func TestSectorChainDetectsLoop(t *testing.T) {
	t.Parallel()

	for _, kind := range []struct {
		name string
		size int
		mini bool
	}{
		{"regular", 6400, false}, // 13 sectors
		{"mini", 1000, true},     // 16 mini sectors
	} {
		unit := sectorSize512
		if kind.mini {
			unit = miniSectSize
		}
		last := uint32(divRoundUp(kind.size, unit) - 1)

		for _, c := range []struct {
			name  string
			links [][2]uint32 // where entries of the table point, from the stream's first sector
			loops bool
		}{
			{"to itself", [][2]uint32{{0, 0}}, true},
			{"back into its consecutive start", [][2]uint32{{5, 2}}, true},
			{"after a gap", [][2]uint32{{2, 6}, {8, 7}}, true},
			{"past its size", [][2]uint32{{last, 0}}, false},
		} {
			t.Run(kind.name+"/"+c.name, func(t *testing.T) {
				t.Parallel()

				data := payload(kind.size, 4)
				root := NewRoot()
				if err := root.AddStream("Data", data); err != nil {
					t.Fatal(err)
				}
				raw := serialize(t, root)
				r, err := Open(bytes.NewReader(raw), int64(len(raw)))
				if err != nil {
					t.Fatal(err)
				}
				start := r.Root.Find("Data").startSec
				for _, l := range c.links {
					byteOrder.PutUint32(tableEntry(t, raw, kind.mini, start+l[0]), start+l[1])
				}

				r, err = Open(bytes.NewReader(raw), int64(len(raw)))
				if err != nil {
					t.Fatal(err)
				}
				got, err := r.Root.Find("Data").Bytes()
				switch {
				case c.loops && !errors.Is(err, ErrCorrupt):
					t.Fatalf("Bytes: %d bytes, %v; want ErrCorrupt", len(got), err)
				case !c.loops && (err != nil || !bytes.Equal(got, data)):
					t.Fatalf("Bytes: %d bytes, %v", len(got), err)
				}
			})
		}
	}

	// The mini stream itself is a chain of regular sectors, which Open
	// follows.
	t.Run("mini stream", func(t *testing.T) {
		t.Parallel()

		root := NewRoot()
		for i := range 20 { // 20 KiB of mini stream, in 40 sectors
			if err := root.AddStream(fmt.Sprintf("S%d", i), payload(1000, int64(i))); err != nil {
				t.Fatal(err)
			}
		}
		raw := serialize(t, root)
		dirStart := byteOrder.Uint32(raw[0x30:])
		start := byteOrder.Uint32(raw[(int(dirStart)+1)*sectorSize512+0x74:])
		byteOrder.PutUint32(tableEntry(t, raw, false, start+30), start+10)
		if _, err := Open(bytes.NewReader(raw), int64(len(raw))); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("Open: %v, want ErrCorrupt", err)
		}
	})
}

// Opening a stream in consecutive sectors allocates the Stream alone, and
// checking a listed chain for loops allocates nothing when its sectors lie
// close together. Not parallel, as other tests would add to the count.
func TestEntryOpenAllocations(t *testing.T) {
	raw, _ := readPathsFile(t)
	for name, file := range map[string][]byte{
		"consecutive": raw,
		"fragmented":  fragment(t, raw, 1),
	} {
		r, err := Open(bytes.NewReader(file), int64(len(file)))
		if err != nil {
			t.Fatal(err)
		}
		for _, stream := range []string{
			"S08", // 4,095 bytes, in 64 mini sectors
			"S12", // 70,000 bytes, in 137 sectors
		} {
			e := r.Root.Find(stream)
			want := 1.0 // the Stream
			if name == "fragmented" {
				want++ // the list of its sectors
			}
			allocs := testing.AllocsPerRun(10, func() {
				if _, err := e.Open(); err != nil {
					t.Fatal(err)
				}
			})
			if allocs != want {
				t.Errorf("%s %s: %.0f allocations to open it, want %.0f", name, stream, allocs, want)
			}
		}
	}
}

func TestDistinct(t *testing.T) {
	t.Parallel()

	spread := make([]uint32, 0, 300)
	for i := range 300 {
		spread = append(spread, uint32(i*7)) // a range of over 2,000 sectors
	}
	for _, c := range []struct {
		name string
		list []uint32
		want bool
	}{
		{"one", []uint32{9}, true},
		{"same twice", []uint32{9, 9}, false},
		{"close", []uint32{12, 3, 7, 4, 5}, true},
		{"close, repeated", []uint32{12, 3, 7, 4, 7}, false},
		{"more than the range holds", []uint32{3, 4, 5, 3, 4, 5}, false},
		{"spread", spread, true},
		{"spread, repeated", append(slices.Clone(spread), 7*150), false},
		{"far apart", []uint32{0, 1 << 20, 64, 1<<20 - 1}, true},
		{"far apart, repeated", []uint32{0, 1 << 20, 64, 1 << 20}, false},
	} {
		if got := distinct(c.list); got != c.want {
			t.Errorf("%s: distinct = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestSectorRejectsReservedAndOutOfRangeNumbers(t *testing.T) {
	t.Parallel()

	r := writeAndOpen(t, NewRoot())
	if _, err := r.sector(sectorDIFAT); err == nil {
		t.Fatal("expected an error for a reserved sector number")
	}
	beyondEOF := uint32(r.size / int64(r.sectorSize))
	if _, err := r.sector(beyondEOF); err == nil {
		t.Fatal("expected an error for a sector beyond the end of the file")
	}
}

func TestEntryIsRootAndFindMiss(t *testing.T) {
	t.Parallel()

	root := NewRoot()
	if err := root.AddStream("Only", nil); err != nil {
		t.Fatal(err)
	}
	r := writeAndOpen(t, root)
	if !r.Root.IsRoot() {
		t.Fatal("Root.IsRoot() = false, want true")
	}
	if r.Root.Find("Only").IsRoot() {
		t.Fatal("a stream entry reported IsRoot() = true")
	}
	if e := r.Root.Find("Missing"); e != nil {
		t.Fatalf("Find(%q) = %v, want nil", "Missing", e)
	}
}

func TestEntryOpenAndBytesOnNonStreamFail(t *testing.T) {
	t.Parallel()

	root := NewRoot()
	if _, err := root.AddStorage("Sub"); err != nil {
		t.Fatal(err)
	}
	r := writeAndOpen(t, root)

	if _, err := r.Root.Open(); err == nil {
		t.Fatal("Open() on the root storage should fail")
	}
	if _, err := r.Root.Bytes(); err == nil {
		t.Fatal("Bytes() on the root storage should fail")
	}
	sub := r.Root.Find("Sub")
	if _, err := sub.Open(); err == nil {
		t.Fatal("Open() on a non-root storage entry should fail")
	}
}

func TestStreamReadAtAndSeek(t *testing.T) {
	t.Parallel()

	root := NewRoot()
	data := payload(5000, 42) // spans several regular sectors
	if err := root.AddStream("Data", data); err != nil {
		t.Fatal(err)
	}
	r := writeAndOpen(t, root)
	s, err := r.Root.Find("Data").Open()
	if err != nil {
		t.Fatal(err)
	}
	if s.Size() != int64(len(data)) {
		t.Fatalf("Size() = %d, want %d", s.Size(), len(data))
	}

	for _, off := range []int64{0, 1, 511, 512, 513, 4999} {
		buf := make([]byte, 3)
		n, err := s.ReadAt(buf, off)
		if err != nil && err != io.EOF {
			t.Fatalf("ReadAt(off=%d): %v", off, err)
		}
		want := data[off : off+int64(n)]
		if !bytes.Equal(buf[:n], want) {
			t.Fatalf("ReadAt(off=%d) = % X, want % X", off, buf[:n], want)
		}
	}

	// Seek + sequential Read must reproduce the whole stream.
	if _, err := s.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(s)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("sequential read: got %d bytes, want %d", len(got), len(data))
	}
}

func TestOpenErrorsMatchSentinels(t *testing.T) {
	t.Parallel()

	base := minimalValidFile(t)
	patched := func(patch func(b []byte)) []byte {
		b := append([]byte(nil), base...)
		patch(b)
		return b
	}

	cases := []struct {
		name string
		file []byte
		want error
	}{
		{"short header", make([]byte, 100), ErrNotCompoundFile},
		{"bad signature", patched(func(b []byte) { b[0] = 0 }), ErrNotCompoundFile},
		{"unknown version", patched(func(b []byte) { byteOrder.PutUint16(b[0x1A:], 5) }), ErrUnsupported},
		{"directory start beyond the FAT", patched(func(b []byte) { byteOrder.PutUint32(b[0x30:], 0x00FFFFFF) }), ErrCorrupt},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Open(bytes.NewReader(c.file), int64(len(c.file)))
			if !errors.Is(err, c.want) {
				t.Fatalf("Open error = %v, want one matching %v", err, c.want)
			}
		})
	}
}

// treeForNavigation builds Root{ A{ B{ Leaf } Top } Z } for the Lookup and
// Walk tests.
func treeForNavigation(t *testing.T) *Reader {
	t.Helper()

	root := NewRoot()
	a, err := root.AddStorage("A")
	if err != nil {
		t.Fatal(err)
	}
	b, err := a.AddStorage("B")
	if err != nil {
		t.Fatal(err)
	}
	if err := b.AddStream("Leaf", []byte("leaf")); err != nil {
		t.Fatal(err)
	}
	if err := a.AddStream("Top", []byte("top")); err != nil {
		t.Fatal(err)
	}
	if err := root.AddStream("Z", nil); err != nil {
		t.Fatal(err)
	}
	return writeAndOpen(t, root)
}

// Appending to the children of a storage, which share a block with those
// of the others, leaves theirs alone.
func TestChildrenAreSeparate(t *testing.T) {
	t.Parallel()

	r := treeForNavigation(t)
	a, b := r.Root.Find("A"), r.Root.Find("A").Find("B")
	before := slices.Clone(b.Children)
	for _, e := range []*Entry{r.Root, a, b} {
		if cap(e.Children) != len(e.Children) {
			t.Fatalf("%s: %d children, room for %d", e.Name, len(e.Children), cap(e.Children))
		}
	}
	r.Root.Children = append(r.Root.Children, &Entry{Name: "New"})
	a.Children = append(a.Children, &Entry{Name: "New"})
	if !slices.Equal(b.Children, before) {
		t.Fatal("appending to other storages changed the children of B")
	}
	if r.Root.Find("Z") == nil || a.Find("Top") == nil {
		t.Fatal("appending lost children")
	}
}

// Names decode from UTF-16 as utf16.Decode does them, and take no more
// bytes than utf8Bound says.
func TestWriteUTF16(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewSource(1))
	pick := []uint16{0, 'A', 0x7F, 0x80, 0xE9, 0x7FF, 0x800, 0xD7FF, 0xD800, 0xDBFF, 0xDC00, 0xDFFF, 0xE000, 0xFFFD, 0xFFFF}
	for range 5000 {
		units := make([]uint16, rng.Intn(33))
		for i := range units {
			units[i] = pick[rng.Intn(len(pick))]
		}
		var b strings.Builder
		writeUTF16(&b, units)
		if want := string(utf16.Decode(units)); b.String() != want {
			t.Fatalf("%04X: %q, want %q", units, b.String(), want)
		}
		if n := utf8Bound(units); n < b.Len() {
			t.Fatalf("%04X: bound %d for %d bytes", units, n, b.Len())
		}
	}
}

func TestNonASCIINamesRoundTrip(t *testing.T) {
	t.Parallel()

	names := []string{"Données", "Ω", "日本語のストリーム", "\x05SummaryInformation", "emoji 😀 pair"}
	root := NewRoot()
	for _, name := range names {
		if err := root.AddStream(name, []byte(name)); err != nil {
			t.Fatal(err)
		}
	}
	r := writeAndOpen(t, root)
	for _, name := range names {
		e := r.Root.Find(name)
		if e == nil || e.Name != name {
			t.Fatalf("%q not found", name)
		}
		if got, err := e.Bytes(); err != nil || string(got) != name {
			t.Fatalf("%q: %q, %v", name, got, err)
		}
	}
}

// Opening a file takes a number of allocations that does not grow with
// its entries: they share one block, as do their names and the children of
// storages. Not parallel, as other tests would add to the count.
func TestOpenAllocations(t *testing.T) {
	root := NewRoot()
	for i := range 1000 {
		if err := root.AddStream(fmt.Sprintf("S%04d", i), payload(100, int64(i))); err != nil {
			t.Fatal(err)
		}
	}
	var b bytes.Buffer
	if _, err := root.WriteTo(&b); err != nil {
		t.Fatal(err)
	}
	raw := b.Bytes()
	allocs := testing.AllocsPerRun(10, func() {
		if _, err := Open(bytes.NewReader(raw), int64(len(raw))); err != nil {
			t.Fatal(err)
		}
	})
	if allocs > 40 {
		t.Errorf("%.0f allocations to open a file of 1,000 streams", allocs)
	}
}

func TestEntryLookup(t *testing.T) {
	t.Parallel()

	r := treeForNavigation(t)

	leaf := r.Root.Lookup("a/B/leaf") // elements match case-insensitively
	if leaf == nil || leaf.Name != "Leaf" {
		t.Fatalf("Lookup(a/B/leaf) = %v, want the Leaf stream", leaf)
	}
	if got := r.Root.Lookup("/A//B/"); got == nil || got.Name != "B" {
		t.Fatalf("Lookup with empty elements = %v, want storage B", got)
	}
	if got := r.Root.Lookup(""); got != r.Root {
		t.Fatalf("Lookup of the empty path = %v, want the receiver", got)
	}
	for _, p := range []string{"Missing", "A/Missing", "A/Top/Below"} {
		if got := r.Root.Lookup(p); got != nil {
			t.Fatalf("Lookup(%q) = %v, want nil", p, got)
		}
	}
}

func TestEntryWalk(t *testing.T) {
	t.Parallel()

	r := treeForNavigation(t)
	collect := func(skip string, stop error) ([]string, error) {
		var paths []string
		err := r.Root.Walk(func(p string, e *Entry) error {
			paths = append(paths, p)
			if p == skip {
				return fs.SkipDir
			}
			if stop != nil && p == "A/B" {
				return stop
			}
			if r.Root.Lookup(p) != e {
				t.Errorf("Lookup(%q) does not return the walked entry", p)
			}
			return nil
		})
		return paths, err
	}

	got, err := collect("", nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"A", "A/B", "A/B/Leaf", "A/Top", "Z"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Walk visited %v, want %v", got, want)
	}

	got, err = collect("A/B", nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"A", "A/B", "A/Top", "Z"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Walk with SkipDir visited %v, want %v", got, want)
	}

	stop := errors.New("stop")
	got, err = collect("", stop)
	if err != stop {
		t.Fatalf("Walk error = %v, want the callback's error", err)
	}
	if want := []string{"A", "A/B"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Walk visited %v before stopping, want %v", got, want)
	}
}

// TestOpenVersion4 reads a hand-assembled 4096-byte-sector file, since the
// writer only produces version 3.
// version4File returns a version 4 file, with 4096-byte sectors, holding
// one stream named Data in regular sectors.
func version4File(data []byte) []byte {
	const sec = 4096
	if len(data) < miniStreamCap || len(data) > 2*sec {
		panic("version4File: the stream must take one or two regular sectors")
	}

	head := make([]byte, sec)
	copy(head, magic[:])
	byteOrder.PutUint16(head[0x1A:], 4)      // major version
	byteOrder.PutUint16(head[0x1C:], 0xFFFE) // byte order mark
	byteOrder.PutUint16(head[0x1E:], 12)     // sector shift -> 4096-byte sectors
	byteOrder.PutUint16(head[0x20:], 6)      // mini sector shift
	byteOrder.PutUint32(head[0x28:], 1)      // directory sectors
	byteOrder.PutUint32(head[0x2C:], 1)      // FAT sectors
	byteOrder.PutUint32(head[0x30:], 1)      // directory starts at sector 1
	byteOrder.PutUint32(head[0x38:], miniStreamCap)
	byteOrder.PutUint32(head[0x3C:], sectorEndOfChain) // no mini FAT
	byteOrder.PutUint32(head[0x44:], sectorEndOfChain) // no DIFAT
	for i := range headerFatSlots {
		byteOrder.PutUint32(head[0x4C+4*i:], sectorFree)
	}
	byteOrder.PutUint32(head[0x4C:], 0) // the FAT is sector 0

	fat := encodeU32Table([]uint32{sectorFAT, sectorEndOfChain, 3, sectorEndOfChain}, sec/4)
	dir := encodeDirentArray([]*plannedEntry{
		{name: "Root Entry", kind: KindRoot, color: nodeColorBlack, left: noChild, right: noChild, child: 1, start: sectorEndOfChain},
		{name: "Data", kind: KindStream, color: nodeColorBlack, left: noChild, right: noChild, child: noChild, start: 2, size: uint64(len(data))},
	}, sec/direntSize)

	return bytes.Join([][]byte{head, fat, dir, data, make([]byte, 2*sec-len(data))}, nil)
}

func TestOpenVersion4(t *testing.T) {
	t.Parallel()

	data := payload(5000, 11) // two sectors, the second one partly used
	file := version4File(data)

	r, err := Open(bytes.NewReader(file), int64(len(file)))
	if err != nil {
		t.Fatal(err)
	}
	if r.Version() != 4 || r.SectorSize() != 4096 {
		t.Fatalf("Version, SectorSize = %d, %d; want 4, 4096", r.Version(), r.SectorSize())
	}
	got, err := r.Root.Find("Data").Bytes()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("got %d bytes that differ from the %d written", len(got), len(data))
	}
}

func TestStreamSeekVariants(t *testing.T) {
	t.Parallel()

	root := NewRoot()
	data := payload(100, 3)
	if err := root.AddStream("Data", data); err != nil {
		t.Fatal(err)
	}
	r := writeAndOpen(t, root)
	s, err := r.Root.Find("Data").Open()
	if err != nil {
		t.Fatal(err)
	}

	if pos, err := s.Seek(10, io.SeekStart); err != nil || pos != 10 {
		t.Fatalf("Seek(10, SeekStart) = %d, %v", pos, err)
	}
	if pos, err := s.Seek(5, io.SeekCurrent); err != nil || pos != 15 {
		t.Fatalf("Seek(5, SeekCurrent) = %d, %v", pos, err)
	}
	if pos, err := s.Seek(-10, io.SeekEnd); err != nil || pos != int64(len(data))-10 {
		t.Fatalf("Seek(-10, SeekEnd) = %d, %v", pos, err)
	}
	if _, err := s.Seek(-1, io.SeekStart); err == nil {
		t.Fatal("expected an error seeking to a negative position")
	}
	if _, err := s.Seek(0, 99); err == nil {
		t.Fatal("expected an error for an invalid whence value")
	}
}

func TestStreamReadAtNegativeOffset(t *testing.T) {
	t.Parallel()

	root := NewRoot()
	if err := root.AddStream("Data", payload(10, 1)); err != nil {
		t.Fatal(err)
	}
	r := writeAndOpen(t, root)
	s, err := r.Root.Find("Data").Open()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReadAt(make([]byte, 1), -1); err == nil {
		t.Fatal("expected an error for a negative ReadAt offset")
	}
}

func TestStreamSmallerThanMiniCutoffOutOfRangeMiniSector(t *testing.T) {
	t.Parallel()

	root := NewRoot()
	if err := root.AddStream("Tiny", payload(10, 5)); err != nil {
		t.Fatal(err)
	}
	r := writeAndOpen(t, root)
	s, err := r.Root.Find("Tiny").Open()
	if err != nil {
		t.Fatal(err)
	}
	s.chain = chain{n: 2, list: []uint32{s.chain.at(0), 1 << 20}}
	s.size += miniSectSize
	if _, err := io.ReadAll(s); err == nil {
		t.Fatal("expected an error reading a mini sector beyond the mini stream container")
	}
}

type countingReaderAt struct {
	r     io.ReaderAt
	calls atomic.Int64
}

func (c *countingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	c.calls.Add(1)
	return c.r.ReadAt(p, off)
}

// readPathsFile returns a file holding streams of sizes around the mini
// sector, sector and mini stream cutoff sizes, and their content by name.
// Its mini stream is several times the size of a Reader's window on it.
func readPathsFile(t *testing.T) ([]byte, map[string][]byte) {
	t.Helper()

	sizes := append([]int{0, 1, 63, 64, 65, 511, 512, 513, 4095, 4096, 4097, 20_000, 70_000},
		slices.Repeat([]int{3000}, 3*miniWindowSize/3000)...)
	root := NewRoot()
	want := map[string][]byte{}
	for i, size := range sizes {
		name := fmt.Sprintf("S%02d", i)
		want[name] = payload(size, int64(i))
		if err := root.AddStream(name, want[name]); err != nil {
			t.Fatal(err)
		}
	}
	var file bytes.Buffer
	if _, err := root.WriteTo(&file); err != nil {
		t.Fatal(err)
	}
	return file.Bytes(), want
}

// checkReadPaths checks that every way of reading the streams of r returns
// their content, whatever their size and however the reads are split.
func checkReadPaths(t *testing.T, r *Reader, want map[string][]byte) {
	t.Helper()

	rng := rand.New(rand.NewSource(1))
	for name, data := range want {
		e := r.Root.Find(name)
		if got, err := e.Bytes(); err != nil || !bytes.Equal(got, data) {
			t.Fatalf("%s Bytes: %d bytes, %v", name, len(got), err)
		}
		s, err := e.Open()
		if err != nil {
			t.Fatal(err)
		}
		var chunks []byte
		buf := make([]byte, 7)
		for {
			n, err := s.Read(buf)
			chunks = append(chunks, buf[:n]...)
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		if !bytes.Equal(chunks, data) {
			t.Fatalf("%s read in 7-byte chunks: %d bytes", name, len(chunks))
		}
		for range 40 {
			if len(data) == 0 {
				break
			}
			off := rng.Intn(len(data))
			p := make([]byte, rng.Intn(len(data)-off)+1)
			if n, err := s.ReadAt(p, int64(off)); err != nil && err != io.EOF || !bytes.Equal(p[:n], data[off:off+n]) || n != len(p) {
				t.Fatalf("%s ReadAt(%d, %d): %d, %v", name, off, len(p), n, err)
			}
		}
	}
}

func TestMiniStreamWindowFitsSmallFile(t *testing.T) {
	t.Parallel()

	raw := smallMiniStreamFile(t)
	r, err := Open(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	if got := cap(r.window.buf); got != sectorSize512 {
		t.Errorf("the window on a %d-byte mini stream has a %d-byte buffer, want %d", r.Root.Size, got, sectorSize512)
	}
	for i, size := range []int{100, 200} {
		if got, err := r.Root.Find(fmt.Sprintf("S%d", i)).Bytes(); err != nil || !bytes.Equal(got, payload(size, int64(i))) {
			t.Fatalf("S%d: %d bytes, %v", i, len(got), err)
		}
	}
}

func TestMiniStreamWindowDamagedRoot(t *testing.T) {
	t.Parallel()

	rootEntry := func(raw []byte) []byte {
		dirStart := byteOrder.Uint32(raw[0x30:])
		return raw[(int(dirStart)+1)*sectorSize512:][:direntSize]
	}

	t.Run("not a root", func(t *testing.T) {
		t.Parallel()

		raw := smallMiniStreamFile(t)
		rootEntry(raw)[0x42] = byte(KindStorage)
		if _, err := Open(bytes.NewReader(raw), int64(len(raw))); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("Open: %v, want ErrCorrupt", err)
		}
	})

	t.Run("directory beyond the file", func(t *testing.T) {
		t.Parallel()

		raw := smallMiniStreamFile(t)
		byteOrder.PutUint32(raw[0x30:], uint32(len(raw)/sectorSize512))
		if _, err := Open(bytes.NewReader(raw), int64(len(raw))); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("Open: %v, want ErrCorrupt", err)
		}
	})

	t.Run("no mini stream", func(t *testing.T) {
		t.Parallel()

		raw := smallMiniStreamFile(t)
		byteOrder.PutUint32(rootEntry(raw)[0x74:], sectorEndOfChain)
		r, err := Open(bytes.NewReader(raw), int64(len(raw)))
		if err != nil {
			t.Fatal(err)
		}
		if r.window.buf != nil {
			t.Errorf("a window of %d bytes on a missing mini stream", len(r.window.buf))
		}
		if _, err := r.Root.Find("S0").Bytes(); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("S0 Bytes: %v, want ErrCorrupt", err)
		}
	})
}

func TestReadPaths(t *testing.T) {
	t.Parallel()

	raw, want := readPathsFile(t)
	c := &countingReaderAt{r: bytes.NewReader(raw)}
	r, err := Open(c, int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	if n := c.calls.Load(); n > 5 {
		t.Errorf("%d reads to open a small file", n)
	}
	if len(r.window.buf) != miniWindowSize {
		t.Errorf("the window on the mini stream has %d bytes of the buffer tables were read through", len(r.window.buf))
	}

	checkReadPaths(t, r, want)

	// A stream in consecutive sectors, or consecutive mini sectors, is
	// described without listing them, and read at once, if at all: the
	// mini stream may already hold it.
	if r.rootChain.list != nil {
		t.Error("the mini stream's consecutive sectors are listed")
	}
	for _, name := range []string{
		"S08", // 4,095 bytes, in 64 mini sectors
		"S12", // 70,000 bytes, in 137 sectors
	} {
		s, err := r.Root.Find(name).Open()
		if err != nil {
			t.Fatal(err)
		}
		if s.chain.list != nil {
			t.Errorf("%s: its consecutive sectors are listed", name)
		}
		c.calls.Store(0)
		if _, err := io.ReadFull(s, make([]byte, s.Size())); err != nil {
			t.Fatal(err)
		}
		if n := c.calls.Load(); n > 1 {
			t.Errorf("%s: %d reads for a stream in consecutive sectors", name, n)
		}
	}
}

// Reads work the same when no stream, nor the mini stream itself, is in
// consecutive sectors.
func TestReadPathsFragmented(t *testing.T) {
	t.Parallel()

	raw, want := readPathsFile(t)
	raw = fragment(t, raw, 1)
	r, err := Open(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	if r.rootChain.list == nil {
		t.Fatal("the mini stream is still in consecutive sectors")
	}
	for _, name := range []string{"S08", "S12"} {
		if s, err := r.Root.Find(name).Open(); err != nil || s.chain.list == nil {
			t.Fatalf("%s: still in consecutive sectors (%v)", name, err)
		}
	}

	checkReadPaths(t, r, want)
}

// eofAtEnd is an io.ReaderAt that reports io.EOF with every read reaching
// the end of its input, a complete one included, as io.ReaderAt allows.
type eofAtEnd struct {
	r    *bytes.Reader
	eofs atomic.Int64
}

func (e *eofAtEnd) ReadAt(p []byte, off int64) (int, error) {
	n, err := e.r.ReadAt(p, off)
	if err == nil && off+int64(n) == e.r.Size() {
		e.eofs.Add(1)
		return n, io.EOF
	}
	return n, err
}

// A source that reports io.EOF along with a complete read of its end is
// read like any other.
func TestOpenSourceReportsEOFAtEnd(t *testing.T) {
	t.Parallel()

	raw, want := readPathsFile(t)
	for name, file := range map[string][]byte{
		"consecutive": raw,
		"fragmented":  fragment(t, raw, 1),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			src := &eofAtEnd{r: bytes.NewReader(file)}
			r, err := Open(src, int64(len(file)))
			if err != nil {
				t.Fatal(err)
			}
			checkReadPaths(t, r, want)
			if src.eofs.Load() == 0 {
				t.Fatal("no read reached the end of the file")
			}
		})
	}
}

// Tables larger than the buffer Open reads them through, and in sectors
// that do not follow one another, are read whole.
func TestOpenLargeTables(t *testing.T) {
	t.Parallel()

	root := NewRoot()
	want := map[string][]byte{
		"Big": payload(5<<20, 1), // 40 KiB of FAT
	}
	for i := range 600 { // 75 KiB of directory, 37 KiB of mini FAT
		want[fmt.Sprintf("S%03d", i)] = payload(1000, int64(i))
	}
	for name, data := range want {
		if err := root.AddStream(name, data); err != nil {
			t.Fatal(err)
		}
	}
	var file bytes.Buffer
	if _, err := root.WriteTo(&file); err != nil {
		t.Fatal(err)
	}
	if n := len(want) * direntSize; n <= tableBufSize {
		t.Fatalf("the directory, %d bytes, fits in the table buffer", n)
	}

	for _, raw := range [][]byte{file.Bytes(), fragment(t, file.Bytes(), 2)} {
		r, err := Open(bytes.NewReader(raw), int64(len(raw)))
		if err != nil {
			t.Fatal(err)
		}
		if len(r.fat)*4 <= tableBufSize || len(r.miniFat)*4 <= tableBufSize {
			t.Fatalf("FAT of %d and mini FAT of %d entries fit in the table buffer", len(r.fat), len(r.miniFat))
		}
		if len(r.Root.Children) != len(want) {
			t.Fatalf("%d entries, want %d", len(r.Root.Children), len(want))
		}
		for name, data := range want {
			if got, err := r.Root.Find(name).Bytes(); err != nil || !bytes.Equal(got, data) {
				t.Fatalf("%s: %d bytes, %v", name, len(got), err)
			}
		}
	}
}

// A stream is read whole whatever the runs of its sectors and wherever they
// lie, and sectors close together in the file are read together.
func TestReadScattered(t *testing.T) {
	t.Parallel()

	const sectors = 4096
	file := make([]byte, (sectors+1)*sectorSize512) // a header, then the sectors
	for sec := range sectors {
		copy(file[(sec+1)*sectorSize512:], payload(sectorSize512, int64(sec)))
	}
	rng := rand.New(rand.NewSource(3))
	shuffled := func(from, n int) []uint32 {
		out := make([]uint32, n)
		for i, j := range rng.Perm(n) {
			out[i] = uint32(from + j)
		}
		return out
	}
	consecutive := func(from, n int) []uint32 {
		out := make([]uint32, n)
		for i := range out {
			out[i] = uint32(from + i)
		}
		return out
	}

	interleaved := make([]uint32, 0, 1000)
	for sec := 0; sec < 2000; sec += 2 {
		interleaved = append(interleaved, uint32(sec))
	}
	var sparse []uint32
	for sec := 7; sec < sectors; sec += 600 {
		sparse = append(sparse, uint32(sec))
	}
	runs := make([]uint32, 0, sectors)
	for i, from := range rng.Perm(sectors / 64) { // runs of 40 or 3 sectors
		runs = append(runs, consecutive(from*64, []int{40, 3}[i%2])...)
	}

	for _, c := range []struct {
		name     string
		list     []uint32
		maxReads int
	}{
		{"shuffled", shuffled(100, 1000), 9}, // 9 blocks
		{"interleaved", interleaved, 16},     // 16 blocks, half wanted
		{"two clusters", append(shuffled(0, 100), shuffled(3900, 196)...), 3},
		{"runs", runs, 64},              // each run on its own
		{"sparse", sparse, len(sparse)}, // one read each
		{"one sector", []uint32{9}, 1},
	} {
		reads := &countingReaderAt{r: bytes.NewReader(file)}
		r := &Reader{src: reads, size: int64(len(file)), sectorSize: sectorSize512}
		s := &Stream{r: r, chain: chain{n: len(c.list), list: c.list}, size: int64(len(c.list)) * sectorSize512}
		var want []byte
		for _, sec := range c.list {
			want = append(want, file[(sec+1)*sectorSize512:(sec+2)*sectorSize512]...)
		}
		got := make([]byte, len(want))
		if n, err := s.ReadAt(got, 0); n != len(want) || err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%s: read %d bytes, %v", c.name, n, err)
		}
		if n := reads.calls.Load(); n > int64(c.maxReads) {
			t.Errorf("%s: %d reads of the file, want at most %d", c.name, n, c.maxReads)
		}
	}
}

// A damaged file can record a stream much larger than its sector chain:
// Bytes returns what the chain holds, without allocating the recorded size.
func TestBytesOfOversizedStream(t *testing.T) {
	t.Parallel()

	root := NewRoot()
	data := payload(10_000, 9)
	if err := root.AddStream("Data", data); err != nil {
		t.Fatal(err)
	}
	var file bytes.Buffer
	if _, err := root.WriteTo(&file); err != nil {
		t.Fatal(err)
	}
	raw := file.Bytes()
	dir := bytes.Index(raw, []byte{'D', 0, 'a', 0, 't', 0, 'a', 0, 0, 0})
	if dir < 0 {
		t.Fatal("directory entry not found")
	}
	byteOrder.PutUint32(raw[dir+0x78:], 0x7fffffff) // version 3 sizes have 32 bits
	r, err := Open(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	got, err := r.Root.Find("Data").Bytes()
	if !errors.Is(err, io.ErrUnexpectedEOF) || !bytes.Equal(got[:len(data)], data) || len(got) > 64<<10 {
		t.Fatalf("Bytes: %d bytes, %v", len(got), err)
	}
}

// A Reader can be read from several goroutines; run with -race.
func TestConcurrentReads(t *testing.T) {
	t.Parallel()

	root := NewRoot()
	for i := range 40 {
		if err := root.AddStream(fmt.Sprintf("S%d", i), payload(100+i*300, int64(i))); err != nil {
			t.Fatal(err)
		}
	}
	r := writeAndOpen(t, root)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 40 {
				if got, err := r.Root.Find(fmt.Sprintf("S%d", i)).Bytes(); err != nil || !bytes.Equal(got, payload(100+i*300, int64(i))) {
					t.Errorf("S%d: %v", i, err)
				}
			}
		}()
	}
	wg.Wait()
}

// FileOffset says where each byte of a stream lies in the file, in regular
// sectors or in the mini stream, consecutive or not, and a byte changed
// there in place reads back changed.
func TestStreamFileOffset(t *testing.T) {
	t.Parallel()

	raw, want := readPathsFile(t)
	for name, file := range map[string][]byte{
		"consecutive": raw,
		"fragmented":  fragment(t, raw, 1),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r, err := Open(bytes.NewReader(file), int64(len(file)))
			if err != nil {
				t.Fatal(err)
			}
			patched := bytes.Clone(file)
			changed := map[string][]byte{}
			for stream, data := range want {
				s, err := r.Root.Find(stream).Open()
				if err != nil {
					t.Fatal(err)
				}
				for off := range data {
					if pos, err := s.FileOffset(int64(off)); err != nil || file[pos] != data[off] {
						t.Fatalf("%s FileOffset(%d) = %d, %v", stream, off, pos, err)
					}
				}
				for _, off := range []int64{-1, int64(len(data))} {
					if pos, err := s.FileOffset(off); err == nil {
						t.Fatalf("%s FileOffset(%d) = %d, want an error for an offset outside %d bytes", stream, off, pos, len(data))
					}
				}

				// Flip its first, middle and last bytes in place.
				changed[stream] = bytes.Clone(data)
				if len(data) == 0 {
					continue
				}
				for _, off := range slices.Compact([]int{0, len(data) / 2, len(data) - 1}) {
					pos, err := s.FileOffset(int64(off))
					if err != nil {
						t.Fatal(err)
					}
					patched[pos] ^= 0xFF
					changed[stream][off] ^= 0xFF
				}
			}

			r, err = Open(bytes.NewReader(patched), int64(len(patched)))
			if err != nil {
				t.Fatal(err)
			}
			for stream, data := range changed {
				if got, err := r.Root.Find(stream).Bytes(); err != nil || !bytes.Equal(got, data) {
					t.Fatalf("%s after patching it in place: %d bytes, %v", stream, len(got), err)
				}
			}
		})
	}

	t.Run("version 4", func(t *testing.T) {
		t.Parallel()

		data := payload(5000, 11)
		file := version4File(data)
		r, err := Open(bytes.NewReader(file), int64(len(file)))
		if err != nil {
			t.Fatal(err)
		}
		s, err := r.Root.Find("Data").Open()
		if err != nil {
			t.Fatal(err)
		}
		for off := range data {
			if pos, err := s.FileOffset(int64(off)); err != nil || file[pos] != data[off] {
				t.Fatalf("FileOffset(%d) = %d, %v", off, pos, err)
			}
		}
	})
}

// FileOffset wraps ErrCorrupt for a byte of a stream that the file does not
// hold.
func TestStreamFileOffsetDamaged(t *testing.T) {
	t.Parallel()

	root := NewRoot()
	data := payload(10_000, 9) // in 20 sectors
	if err := root.AddStream("Data", data); err != nil {
		t.Fatal(err)
	}
	if err := root.AddStream("Tiny", payload(10, 5)); err != nil {
		t.Fatal(err)
	}
	raw := serialize(t, root)

	// The directory records a size larger than the chain holds.
	dir := bytes.Index(raw, []byte{'D', 0, 'a', 0, 't', 0, 'a', 0, 0, 0})
	if dir < 0 {
		t.Fatal("directory entry not found")
	}
	byteOrder.PutUint32(raw[dir+0x78:], 20_000)
	r, err := Open(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	open := func(name string) *Stream {
		s, err := r.Root.Find(name).Open()
		if err != nil {
			t.Fatal(err)
		}
		return s
	}

	s := open("Data")
	if _, err := s.FileOffset(int64(len(data)) - 1); err != nil {
		t.Fatalf("FileOffset of the last byte the chain holds: %v", err)
	}
	if pos, err := s.FileOffset(15_000); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("FileOffset past the chain = %d, %v; want ErrCorrupt", pos, err)
	}

	s = open("Data")
	s.chain = chain{n: 1, list: []uint32{uint32(r.size / sectorSize512)}}
	if pos, err := s.FileOffset(0); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("FileOffset in a sector beyond the end of the file = %d, %v; want ErrCorrupt", pos, err)
	}

	s = open("Tiny")
	s.chain = chain{n: 2, list: []uint32{s.chain.at(0), 1 << 20}}
	s.size += miniSectSize
	if _, err := s.FileOffset(5); err != nil {
		t.Fatalf("FileOffset in the mini stream: %v", err)
	}
	if pos, err := s.FileOffset(miniSectSize); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("FileOffset in a mini sector beyond the mini stream = %d, %v; want ErrCorrupt", pos, err)
	}
}
