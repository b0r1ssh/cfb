package benchmarks_test

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"testing"

	abemedia "github.com/abemedia/go-cfb"
	"github.com/b0r1ssh/cfb"
)

// writer adapts one library that can create compound files. write builds
// the tree that ops describe and writes it to w as a version 3 file.
type writer struct {
	name  string
	write func(w io.WriteSeeker, ops []op) error
}

// Of the readers, only these can also write.
var writers = []writer{
	{name: "b0r1ssh/cfb", write: cfbWrite},
	{name: "abemedia/go-cfb", write: abemediaWrite},
}

// BenchmarkWrite builds each fixture's tree from content already in memory
// and writes it to a buffer that is reused, so the numbers reflect the
// writers rather than the destination. Before timing starts, it checks that
// the output reads back as the tree it was given.
func BenchmarkWrite(b *testing.B) {
	for _, fx := range fixtures {
		if fx.ops == nil {
			continue
		}
		b.Run(fx.name, func(b *testing.B) {
			for _, wr := range writers {
				b.Run(wr.name, func(b *testing.B) {
					var out memFile
					if err := verifyWrite(wr, fx, &out); err != nil {
						b.Fatal(err)
					}
					b.ReportAllocs()
					b.SetBytes(fx.total)
					b.ResetTimer()

					for range b.N {
						out.reset()
						if err := wr.write(&out, fx.ops); err != nil {
							b.Fatal(err)
						}
					}
				})
			}
		})
	}
}

// TestWritersAgree checks that what each writer produces reads back, with
// b0r1ssh/cfb and richardlehane/mscfb, as the tree it was given.
func TestWritersAgree(t *testing.T) {
	for _, fx := range fixtures {
		if fx.ops == nil {
			continue
		}
		t.Run(fx.name, func(t *testing.T) {
			for _, wr := range writers {
				if err := verifyWrite(wr, fx, &memFile{}); err != nil {
					t.Errorf("%s: %v", wr.name, err)
				}
			}
		})
	}
}

// verifyWrite writes fx's tree with wr into out and reads the result back
// with b0r1ssh/cfb and richardlehane/mscfb.
func verifyWrite(wr writer, fx *fixture, out *memFile) error {
	out.reset()
	if err := wr.write(out, fx.ops); err != nil {
		return err
	}
	written := *fx
	written.data = out.buf
	for _, rd := range readers[:2] {
		if err := verify(rd, &written); err != nil {
			return fmt.Errorf("output read with %s: %w", rd.name, err)
		}
	}
	return nil
}

func cfbWrite(w io.WriteSeeker, ops []op) error {
	storages := map[string]*cfb.Storage{"": cfb.NewRoot()}
	for _, o := range ops {
		parent := storages[o.parent]
		if o.data != nil {
			if err := parent.AddStream(o.name, o.data); err != nil {
				return err
			}
			continue
		}
		s, err := parent.AddStorage(o.name)
		if err != nil {
			return err
		}
		storages[o.path()] = s
	}
	_, err := storages[""].WriteTo(w)
	return err
}

func abemediaWrite(w io.WriteSeeker, ops []op) error {
	aw := abemedia.NewWriterV3(w)
	storages := map[string]*abemedia.StorageWriter{"": aw.StorageWriter}
	for _, o := range ops {
		parent := storages[o.parent]
		if o.data != nil {
			s, err := parent.CreateStream(o.name)
			if err != nil {
				return err
			}
			if _, err := s.Write(o.data); err != nil {
				return err
			}
			if err := s.Close(); err != nil {
				return err
			}
			continue
		}
		s, err := parent.CreateStorage(o.name)
		if err != nil {
			return err
		}
		storages[o.path()] = s
	}
	return aw.Close()
}

// memFile is an in-memory io.WriteSeeker: abemedia/go-cfb needs to seek
// back to write the header, b0r1ssh/cfb only needs an io.Writer.
type memFile struct {
	buf []byte
	pos int
}

func (m *memFile) Write(p []byte) (int, error) {
	end := m.pos + len(p)
	if end > len(m.buf) {
		n := len(m.buf)
		m.buf = slices.Grow(m.buf, end-n)[:end]
		clear(m.buf[n:m.pos])
	}
	copy(m.buf[m.pos:], p)
	m.pos = end
	return len(p), nil
}

func (m *memFile) Seek(offset int64, whence int) (int64, error) {
	var pos int64
	switch whence {
	case io.SeekStart:
		pos = offset
	case io.SeekCurrent:
		pos = int64(m.pos) + offset
	case io.SeekEnd:
		pos = int64(len(m.buf)) + offset
	default:
		return 0, errors.New("memFile: invalid whence")
	}
	if pos < 0 {
		return 0, errors.New("memFile: negative position")
	}
	m.pos = int(pos)
	return pos, nil
}

// reset empties the file and keeps its buffer.
func (m *memFile) reset() {
	m.buf, m.pos = m.buf[:0], 0
}
