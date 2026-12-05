package benchmarks_test

import (
	"errors"
	"fmt"
	"io"

	velocidex "github.com/Velocidex/go-mscfb/parser"
	abemedia "github.com/abemedia/go-cfb"
	asalih "github.com/asalih/go-mscfb"
	"github.com/b0r1ssh/cfb"
	"github.com/extrame/ole2"
	"github.com/richardlehane/mscfb"
)

// file is what the readers are given: an *os.File or a *bytes.Reader.
// Some libraries take an io.ReaderAt, others an io.ReadSeeker.
type file interface {
	io.ReaderAt
	io.ReadSeeker
}

// reader adapts one library. readAll opens the file and reads every
// stream whole into buf, which can hold the largest one, calling visit with
// each stream's name and content; it returns the number of streams and of
// bytes read. Each adapter uses the library's own public API, the way its
// documentation shows, so the numbers reflect what a program using it
// would see.
type reader struct {
	name    string
	readAll func(f file, size int64, buf []byte, visit func(name string, data []byte)) (int, int64, error)
}

var readers = []reader{
	{name: "b0r1ssh/cfb", readAll: cfbReadAll},
	{name: "richardlehane/mscfb", readAll: mscfbReadAll},
	{name: "abemedia/go-cfb", readAll: abemediaReadAll},
	{name: "asalih/go-mscfb", readAll: asalihReadAll},
	{name: "Velocidex/go-mscfb", readAll: velocidexReadAll},
	{name: "extrame/ole2", readAll: ole2ReadAll},
}

// b0r1ssh/cfb

func cfbReadAll(f file, size int64, buf []byte, visit func(string, []byte)) (int, int64, error) {
	r, err := cfb.Open(f, size)
	if err != nil {
		return 0, 0, err
	}
	streams, total := 0, int64(0)
	err = r.Root.Walk(func(path string, e *cfb.Entry) error {
		if e.Kind != cfb.KindStream {
			return nil
		}
		s, err := e.Open()
		if err != nil {
			return err
		}
		n, err := io.ReadFull(s, buf[:e.Size])
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		streams++
		total += int64(n)
		visit(e.Name, buf[:n])
		return nil
	})
	return streams, total, err
}

// richardlehane/mscfb

func mscfbReadAll(f file, _ int64, buf []byte, visit func(string, []byte)) (int, int64, error) {
	doc, err := mscfb.New(f)
	if err != nil {
		return 0, 0, err
	}
	streams, total := 0, int64(0)
	for e, err := doc.Next(); err == nil; e, err = doc.Next() {
		if e.FileInfo().IsDir() {
			continue
		}
		n, err := io.ReadFull(e, buf[:e.Size])
		if err != nil {
			return streams, total, fmt.Errorf("%s: %w", e.Name, err)
		}
		streams++
		total += int64(n)
		visit(e.Name, buf[:n])
	}
	return streams, total, nil
}

// abemedia/go-cfb

func abemediaReadAll(f file, _ int64, buf []byte, visit func(string, []byte)) (int, int64, error) {
	r, err := abemedia.NewReader(f)
	if err != nil {
		return 0, 0, err
	}
	streams, total := 0, int64(0)
	var walk func(s *abemedia.Storage) error
	walk = func(s *abemedia.Storage) error {
		for _, e := range s.Entries {
			switch e := e.(type) {
			case *abemedia.Storage:
				if err := walk(e); err != nil {
					return err
				}
			case *abemedia.Stream:
				n, err := e.ReadAt(buf[:e.Size], 0)
				if err != nil && !(errors.Is(err, io.EOF) && int64(n) == e.Size) {
					return fmt.Errorf("%s: %w", e.Name, err)
				}
				streams++
				total += int64(n)
				visit(e.Name, buf[:n])
			}
		}
		return nil
	}
	err = walk(r.Storage)
	return streams, total, err
}

// asalih/go-mscfb. Its recursive iterator does not descend into storages,
// so the adapter walks the directory entries it exposes and opens streams
// by path.

func asalihWalk(c *asalih.CompoundFile, fn func(path string, e *asalih.DirEntry) error) error {
	entries := c.Directory.DirEntries
	var walk func(id uint32, parent string) error
	walk = func(id uint32, parent string) error {
		if id == asalih.NO_STREAM {
			return nil
		}
		if int(id) >= len(entries) {
			return fmt.Errorf("directory entry %d out of range", id)
		}
		e := entries[id]
		if err := walk(e.LeftSibling, parent); err != nil {
			return err
		}
		p := parent + "/" + e.Name
		if err := fn(p, e); err != nil {
			return err
		}
		if e.ObjType == asalih.ObjStorage {
			if err := walk(e.Child, p); err != nil {
				return err
			}
		}
		return walk(e.RightSibling, parent)
	}
	return walk(entries[asalih.ROOT_STREAM_ID].Child, "")
}

func asalihReadAll(f file, _ int64, buf []byte, visit func(string, []byte)) (int, int64, error) {
	c, err := asalih.Open(f, asalih.ValidationPermissive)
	if err != nil {
		return 0, 0, err
	}
	streams, total := 0, int64(0)
	err = asalihWalk(c, func(path string, e *asalih.DirEntry) error {
		if e.ObjType != asalih.ObjStream {
			return nil
		}
		s, err := c.OpenStream(path)
		if err != nil {
			return err
		}
		n, err := io.ReadFull(s, buf[:e.StreamSize])
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		streams++
		total += int64(n)
		visit(e.Name, buf[:n])
		return nil
	})
	return streams, total, err
}

// Velocidex/go-mscfb lists every directory entry flat, with no paths.

func velocidexReadAll(f file, _ int64, buf []byte, visit func(string, []byte)) (int, int64, error) {
	ctx, err := velocidex.GetOLEContext(f)
	if err != nil {
		return 0, 0, err
	}
	streams, total := 0, int64(0)
	for i, d := range ctx.Directories {
		if d.IsDir || d.Name == "" {
			continue
		}
		ra, _, err := ctx.OpenDirectoryStream(uint64(i))
		if err != nil {
			return streams, total, err
		}
		n, err := ra.ReadAt(buf[:d.Size], 0)
		if err != nil && !(errors.Is(err, io.EOF) && uint64(n) == d.Size) {
			return streams, total, fmt.Errorf("%s: %w", d.Name, err)
		}
		streams++
		total += int64(n)
		visit(d.Name, buf[:n])
	}
	return streams, total, nil
}

// extrame/ole2 lists every directory entry flat, with no paths.

func ole2Dir(f file) (*ole2.Ole, []*ole2.File, error) {
	o, err := ole2.Open(f, "utf-8")
	if err != nil {
		return nil, nil, err
	}
	dir, err := o.ListDir()
	if err != nil {
		return nil, nil, err
	}
	if len(dir) == 0 {
		return nil, nil, errors.New("no root entry")
	}
	return o, dir, nil
}

func ole2ReadAll(f file, _ int64, buf []byte, visit func(string, []byte)) (int, int64, error) {
	o, dir, err := ole2Dir(f)
	if err != nil {
		return 0, 0, err
	}
	streams, total := 0, int64(0)
	for _, d := range dir {
		if d.Type != ole2.USERSTREAM {
			continue
		}
		n, err := io.ReadFull(o.OpenFile(d, dir[0]), buf[:d.Size])
		if err != nil {
			return streams, total, fmt.Errorf("%s: %w", d.Name(), err)
		}
		streams++
		total += int64(n)
		visit(d.Name(), buf[:n])
	}
	return streams, total, nil
}
