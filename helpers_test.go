package cfb

import (
	"bytes"
	"fmt"
	"math/rand"
	"testing"
)

// payload returns n deterministic pseudo-random bytes, so tests can compare
// round-tripped content without storing large literal fixtures.
func payload(n int, seed int64) []byte {
	b := make([]byte, n)
	rand.New(rand.NewSource(seed)).Read(b)
	return b
}

// writeAndOpen serializes root with WriteTo and re-opens the result with
// Open, checking the invariants every writer output must satisfy along the
// way. It is the shared entry point used by both the writer and reader
// round-trip tests.
func writeAndOpen(t *testing.T, root *Storage) *Reader {
	t.Helper()
	var buf bytes.Buffer
	n, err := root.WriteTo(&buf)
	if err != nil {
		t.Fatalf("WriteTo: %v", err)
	}
	if n != int64(buf.Len()) {
		t.Fatalf("WriteTo returned %d, wrote %d bytes", n, buf.Len())
	}
	if buf.Len()%sectorSize512 != 0 {
		t.Fatalf("file size %d is not a multiple of the sector size", buf.Len())
	}
	r, err := Open(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return r
}

// serialize returns the file that WriteTo writes for root.
func serialize(t testing.TB, root *Storage) []byte {
	t.Helper()

	var buf bytes.Buffer
	if _, err := root.WriteTo(&buf); err != nil {
		t.Fatalf("WriteTo: %v", err)
	}
	return buf.Bytes()
}

// fragment returns a copy of the version 3 file raw in which every chain
// is in random order: the sectors of each stream in regular sectors, of the
// mini stream, of the directory and of the mini FAT, and the mini sectors
// of each small stream. The header, the FAT, the mini FAT and the
// directory are rewritten to match. The writer gives each chain consecutive sectors, while files that
// applications have modified in place are often laid out like this.
func fragment(t testing.TB, raw []byte, seed int64) []byte {
	t.Helper()

	out := bytes.Clone(raw)
	r, err := Open(bytes.NewReader(out), int64(len(out)))
	if err != nil {
		t.Fatal(err)
	}
	if r.sectorSize != sectorSize512 {
		t.Fatal("fragment: only 512-byte sectors are supported")
	}
	sector := func(n uint32) []byte {
		off := (int(n) + 1) * sectorSize512
		return out[off : off+sectorSize512]
	}
	follow := func(table []uint32, start uint32) []uint32 {
		var c []uint32
		for s := start; s != sectorEndOfChain; s = table[s] {
			c = append(c, s)
		}
		return c
	}

	// shuffle moves unit i of chain c, which table links, to unit
	// c[perm[i]]: the chain keeps the same set of units. It returns the
	// chain's new first unit.
	rng := rand.New(rand.NewSource(seed))
	shuffle := func(table, c []uint32, unit func(uint32) []byte) uint32 {
		size := len(unit(c[0]))
		perm := rng.Perm(len(c))
		old := make([]byte, len(c)*size)
		for i, s := range c {
			copy(old[i*size:], unit(s))
		}
		for i := range c {
			copy(unit(c[perm[i]]), old[i*size:(i+1)*size])
			next := uint32(sectorEndOfChain)
			if i+1 < len(c) {
				next = c[perm[i+1]]
			}
			table[c[perm[i]]] = next
		}
		return c[perm[0]]
	}

	var entries [][]byte
	for _, d := range follow(r.fat, byteOrder.Uint32(out[0x30:])) {
		for off := 0; off < sectorSize512; off += direntSize {
			entries = append(entries, sector(d)[off:off+direntSize])
		}
	}
	small := func(e []byte) bool { return uint64(byteOrder.Uint32(e[0x78:])) < r.miniCutoff }

	// Regular sectors first, so the mini stream is in its final place when
	// its mini sectors move.
	for _, e := range entries {
		kind := EntryKind(e[0x42])
		if kind != KindRoot && (kind != KindStream || small(e)) {
			continue
		}
		if c := follow(r.fat, byteOrder.Uint32(e[0x74:])); len(c) > 1 {
			byteOrder.PutUint32(e[0x74:], shuffle(r.fat, c, sector))
		}
	}
	container := follow(r.fat, byteOrder.Uint32(entries[0][0x74:]))
	mini := func(m uint32) []byte {
		off := int(m) * miniSectSize
		return sector(container[off/sectorSize512])[off%sectorSize512:][:miniSectSize]
	}
	for _, e := range entries {
		if EntryKind(e[0x42]) != KindStream || !small(e) {
			continue
		}
		if c := follow(r.miniFat, byteOrder.Uint32(e[0x74:])); len(c) > 1 {
			byteOrder.PutUint32(e[0x74:], shuffle(r.miniFat, c, mini))
		}
	}

	// The directory last, as entries points into its sectors.
	for _, at := range []int{0x30, 0x3C} { // the directory, the mini FAT
		if c := follow(r.fat, byteOrder.Uint32(out[at:])); len(c) > 1 {
			byteOrder.PutUint32(out[at:], shuffle(r.fat, c, sector))
		}
	}

	fatSectors, err := r.collectFatLocators(out, int(byteOrder.Uint32(out[0x2C:])),
		byteOrder.Uint32(out[0x44:]), int(byteOrder.Uint32(out[0x48:])), len(out)/sectorSize512)
	if err != nil {
		t.Fatal(err)
	}
	store := func(table, sectors []uint32) {
		for i, s := range sectors {
			sec := sector(s)
			for j := range sectorSize512 / 4 {
				byteOrder.PutUint32(sec[4*j:], table[i*sectorSize512/4+j])
			}
		}
	}
	store(r.fat, fatSectors)
	store(r.miniFat, follow(r.fat, byteOrder.Uint32(out[0x3C:])))
	return out
}

// tableEntry returns the 4 bytes of the version 3 file raw that hold entry
// i of its FAT, or of its mini FAT when mini is set. The FAT sector holding
// it must be one of those the header lists.
func tableEntry(t *testing.T, raw []byte, mini bool, i uint32) []byte {
	t.Helper()

	r, err := Open(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	const per = sectorSize512 / 4
	var sec uint32
	if mini {
		c, err := r.metadataChain(byteOrder.Uint32(raw[0x3C:]))
		if err != nil {
			t.Fatal(err)
		}
		sec = c[i/per]
	} else {
		if i/per >= headerFatSlots {
			t.Fatalf("tableEntry: FAT entry %d is past the sectors the header lists", i)
		}
		sec = byteOrder.Uint32(raw[0x4C+4*(i/per):])
	}
	off := (int(sec)+1)*sectorSize512 + int(i%per)*4
	return raw[off : off+4]
}

func minimalValidFile(t testing.TB) []byte {
	t.Helper()

	var buf bytes.Buffer
	if _, err := NewRoot().WriteTo(&buf); err != nil {
		t.Fatalf("WriteTo: %v", err)
	}
	return buf.Bytes()
}

func smallMiniStreamFile(t *testing.T) []byte {
	t.Helper()

	root := NewRoot()
	for i, size := range []int{100, 200} {
		if err := root.AddStream(fmt.Sprintf("S%d", i), payload(size, int64(i))); err != nil {
			t.Fatal(err)
		}
	}
	var file bytes.Buffer
	if _, err := root.WriteTo(&file); err != nil {
		t.Fatal(err)
	}
	return file.Bytes()
}
