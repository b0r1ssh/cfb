package benchmarks_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/b0r1ssh/cfb"
)

// fixture is one compound file the readers are compared on. Fixtures are
// generated with the b0r1ssh/cfb writer when the benchmarks start, so the
// repository holds no binary test data.
type fixture struct {
	name    string
	path    string            // the file on disk
	data    []byte            // the same bytes, for the in-memory benchmarks
	want    map[string][]byte // content of every stream, by normalized path
	entries int               // storages and streams, the root excluded
	total   int64             // bytes held by all streams
	largest string            // normalized path of the largest stream
	ops     []op              // how the tree was built, for the writers
}

// op adds a storage, or a stream when data is not nil, to the storage at
// parent: a path of names as written, which can start with a control
// character.
type op struct {
	parent string
	name   string
	data   []byte
}

func (o op) path() string {
	if o.parent == "" {
		return o.name
	}
	return o.parent + "/" + o.name
}

var fixtures []*fixture

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	dir, err := os.MkdirTemp("", "cfb-benchmarks-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer os.RemoveAll(dir)

	if fixtures, err = makeFixtures(dir); err != nil {
		fmt.Fprintln(os.Stderr, "generating fixtures:", err)
		return 1
	}
	return m.Run()
}

func makeFixtures(dir string) ([]*fixture, error) {
	msg, err := msgLike().build("msg")
	if err != nil {
		return nil, err
	}
	many, err := manyStreams().build("many-streams")
	if err != nil {
		return nil, err
	}
	large, err := largeStream().build("large")
	if err != nil {
		return nil, err
	}

	fragmented := *large
	fragmented.name = "large-fragmented"
	fragmented.ops = nil // the same tree as large: written once is enough
	if fragmented.data, err = fragment(large.data, 4); err != nil {
		return nil, err
	}

	out := []*fixture{msg, many, large, &fragmented}
	for _, fx := range out {
		fx.path = filepath.Join(dir, fx.name+".cfb")
		if err := os.WriteFile(fx.path, fx.data, 0o600); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// msgLike mimics an Outlook message: property streams of a few hundred
// bytes in the root and in recipient and attachment storages, and a few
// attachments of tens to hundreds of kilobytes.
func msgLike() *builder {
	b := newBuilder(1)
	root := b.root()

	props := func(n node, count int) {
		for i := range count {
			n.stream(fmt.Sprintf("__substg1.0_%04X001F", 0x0E00+i), 16+b.rng.Intn(1024))
		}
		n.stream("__properties_version1.0", 32+16*count)
	}

	props(root, 80)
	nameid := root.storage("__nameid_version1.0")
	for _, name := range []string{"__substg1.0_00020102", "__substg1.0_00030102", "__substg1.0_00040102"} {
		nameid.stream(name, 256+b.rng.Intn(2048))
	}
	for i := range 12 {
		props(root.storage(fmt.Sprintf("__recip_version1.0_#%08X", i)), 20)
	}
	for i := range 6 {
		attach := root.storage(fmt.Sprintf("__attach_version1.0_#%08X", i))
		props(attach, 15)
		attach.stream("__substg1.0_37010102", 20_000+b.rng.Intn(400_000))
	}
	return b
}

// manyStreams holds 2,000 streams small enough to live in the mini stream,
// spread over 20 storages: most of the work is parsing the directory and
// following mini sector chains.
func manyStreams() *builder {
	b := newBuilder(2)
	root := b.root()
	for i := range 20 {
		st := root.storage(fmt.Sprintf("Storage%02d", i))
		for j := range 100 {
			st.stream(fmt.Sprintf("Stream%03d", j), 64+b.rng.Intn(3000))
		}
	}
	return b
}

// largeStream mimics a big workbook: one 16 MiB stream next to the two
// property set streams Office writes.
func largeStream() *builder {
	b := newBuilder(3)
	root := b.root()
	root.stream("Workbook", 16<<20)
	root.stream("\x05SummaryInformation", 420)
	root.stream("\x05DocumentSummaryInformation", 380)
	return b
}

// builder records what it adds to a tree, so that fixtures know the
// expected content of every stream.
type builder struct {
	rng     *rand.Rand
	tree    *cfb.Storage
	want    map[string][]byte
	ops     []op
	entries int
	err     error
}

func newBuilder(seed int64) *builder {
	return &builder{rng: rand.New(rand.NewSource(seed)), tree: cfb.NewRoot(), want: map[string][]byte{}}
}

func (b *builder) root() node {
	return node{b: b, s: b.tree}
}

func (b *builder) build(name string) (*fixture, error) {
	if b.err != nil {
		return nil, b.err
	}
	var buf bytes.Buffer
	if _, err := b.tree.WriteTo(&buf); err != nil {
		return nil, err
	}

	fx := &fixture{name: name, data: buf.Bytes(), want: b.want, entries: b.entries, ops: b.ops}
	for path, data := range b.want {
		fx.total += int64(len(data))
		if fx.largest == "" || len(data) > len(b.want[fx.largest]) {
			fx.largest = path
		}
	}
	return fx, nil
}

type node struct {
	b       *builder
	s       *cfb.Storage
	path    string // normalized, with a trailing slash
	rawPath string // as written
}

func (n node) storage(name string) node {
	sub, err := n.s.AddStorage(name)
	if err != nil {
		n.b.err = errors.Join(n.b.err, err)
		return n
	}
	n.b.entries++
	o := op{parent: n.rawPath, name: name}
	n.b.ops = append(n.b.ops, o)
	return node{b: n.b, s: sub, path: n.path + normalizeName(name) + "/", rawPath: o.path()}
}

func (n node) stream(name string, size int) {
	data := make([]byte, size)
	n.b.rng.Read(data)
	if err := n.s.AddStream(name, data); err != nil {
		n.b.err = errors.Join(n.b.err, err)
		return
	}
	n.b.entries++
	n.b.ops = append(n.b.ops, op{parent: n.rawPath, name: name, data: data})
	n.b.want[n.path+normalizeName(name)] = data
}

// normalizeName drops the control character some names start with, such as
// the 0x05 of "\x05SummaryInformation": mscfb removes it from File.Name
// while cfb keeps it, and paths must match to compare the two readers.
func normalizeName(name string) string {
	if r, size := utf8.DecodeRuneInString(name); size < len(name) && !unicode.IsPrint(r) {
		return name[size:]
	}
	return name
}

func normalizePath(path string) string {
	parts := strings.Split(path, "/")
	for i, p := range parts {
		parts[i] = normalizeName(p)
	}
	return strings.Join(parts, "/")
}

// fragment returns a copy of a version 3 file in which the sectors of
// every stream stored in regular sectors are in random order, with the FAT
// and directory rewritten to match. Files that applications have modified
// in place are often laid out like this, while the cfb writer always gives
// each stream one contiguous run of sectors, which readers can fetch with
// a single read.
func fragment(src []byte, seed int64) ([]byte, error) {
	const (
		sectorSize = 512
		endOfChain = 0xFFFFFFFE
	)
	le := binary.LittleEndian
	out := bytes.Clone(src)
	sector := func(n uint32) []byte {
		off := (int(n) + 1) * sectorSize
		return out[off : off+sectorSize]
	}

	if le.Uint16(out[0x1E:]) != 9 {
		return nil, errors.New("fragment: only 512-byte sectors are supported")
	}

	// The FAT sectors: 109 listed in the header, the rest in DIFAT sectors.
	fatCount := int(le.Uint32(out[0x2C:]))
	fatSectors := make([]uint32, 0, fatCount)
	for i := 0; i < 109 && len(fatSectors) < fatCount; i++ {
		fatSectors = append(fatSectors, le.Uint32(out[0x4C+4*i:]))
	}
	for d := le.Uint32(out[0x44:]); len(fatSectors) < fatCount; {
		sec := sector(d)
		for i := 0; i < 127 && len(fatSectors) < fatCount; i++ {
			fatSectors = append(fatSectors, le.Uint32(sec[4*i:]))
		}
		d = le.Uint32(sec[508:])
	}

	fat := make([]uint32, 0, fatCount*sectorSize/4)
	for _, s := range fatSectors {
		sec := sector(s)
		for i := 0; i < sectorSize/4; i++ {
			fat = append(fat, le.Uint32(sec[4*i:]))
		}
	}

	chain := func(start uint32) []uint32 {
		var c []uint32
		for s := start; s != endOfChain; s = fat[s] {
			c = append(c, s)
		}
		return c
	}

	rng := rand.New(rand.NewSource(seed))
	cutoff := le.Uint32(out[0x38:])
	moved := 0
	for _, d := range chain(le.Uint32(out[0x30:])) {
		dir := sector(d)
		for off := 0; off < sectorSize; off += 128 {
			entry := dir[off : off+128]
			if entry[66] != byte(cfb.KindStream) || le.Uint32(entry[120:]) < cutoff {
				continue
			}
			c := chain(le.Uint32(entry[116:]))
			if len(c) < 2 {
				continue
			}

			// Logical sector i of the stream moves to physical sector
			// c[perm[i]]: the stream keeps the same set of sectors.
			perm := rng.Perm(len(c))
			old := make([]byte, len(c)*sectorSize)
			for i, s := range c {
				copy(old[i*sectorSize:], sector(s))
			}
			for i := range c {
				copy(sector(c[perm[i]]), old[i*sectorSize:(i+1)*sectorSize])
				next := uint32(endOfChain)
				if i+1 < len(c) {
					next = c[perm[i+1]]
				}
				fat[c[perm[i]]] = next
			}
			le.PutUint32(entry[116:], c[perm[0]])
			moved++
		}
	}
	if moved == 0 {
		return nil, errors.New("fragment: no stream in regular sectors")
	}

	for i, s := range fatSectors {
		sec := sector(s)
		for j := 0; j < sectorSize/4; j++ {
			le.PutUint32(sec[4*j:], fat[i*sectorSize/4+j])
		}
	}
	return out, nil
}
