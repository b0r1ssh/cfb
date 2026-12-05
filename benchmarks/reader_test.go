package benchmarks_test

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"path"
	"testing"
)

// Sinks, so the compiler cannot drop the work being timed.
var (
	benchmarkStreams int
	benchmarkBytes   int64
)

// knownFailures lists, by reader and fixture, the files TestReadersAgree
// expects a reader to get wrong, and why. The benchmarks skip them.
var knownFailures = map[string]string{
	"Velocidex/go-mscfb/many-streams":     velocidexMaxSectors,
	"Velocidex/go-mscfb/large":            velocidexDIFAT,
	"Velocidex/go-mscfb/large-fragmented": velocidexDIFAT,
	"extrame/ole2/msg":                    ole2MiniFAT,
	"extrame/ole2/many-streams":           ole2MiniFAT,
}

const (
	velocidexMaxSectors = "stops every sector chain after 1,024 sectors (MAX_SECTORS), " +
		"which cuts the file's mini stream of over 3 MB short"
	velocidexDIFAT = "skips one FAT sector listed in each DIFAT sector, so a file over about 7 MB " +
		"loses part of its FAT; it would also stop the 16 MiB stream after 1,024 sectors"
	ole2MiniFAT = "builds the mini FAT from its first sector only, so small streams " +
		"past the first 127 mini sectors are read wrong"
)

// BenchmarkReadAllStreams opens each file from disk and reads every stream
// in it, as a program extracting a document's content would. Before timing
// starts, it checks that the reader gets every stream with its content.
func BenchmarkReadAllStreams(b *testing.B) {
	for _, fx := range fixtures {
		b.Run(fx.name, func(b *testing.B) {
			for _, rd := range readers {
				b.Run(rd.name, func(b *testing.B) {
					if reason, ok := knownFailures[rd.name+"/"+fx.name]; ok {
						b.Skip(reason)
					}
					if err := verify(rd, fx); err != nil {
						b.Fatal(err)
					}
					buf := make([]byte, len(fx.want[fx.largest]))
					b.ReportAllocs()
					b.SetBytes(fx.total)
					b.ResetTimer()

					for range b.N {
						streams, n, err := readFile(rd, fx.path, buf)
						if err != nil {
							b.Fatal(err)
						}
						if streams != len(fx.want) || n != fx.total {
							b.Fatalf("read %d streams and %d bytes, want %d streams and %d bytes",
								streams, n, len(fx.want), fx.total)
						}
						benchmarkStreams, benchmarkBytes = streams, n
					}
				})
			}
		})
	}
}

func readFile(rd reader, name string, buf []byte) (int, int64, error) {
	f, err := os.Open(name)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return 0, 0, err
	}
	return rd.readAll(f, st.Size(), buf, ignore)
}

// TestReadersAgree checks that every reader reads each stream of each
// fixture with the content it was written with, so that the benchmarks
// time the same work, and that the cases listed in knownFailures still
// fail.
func TestReadersAgree(t *testing.T) {
	for _, fx := range fixtures {
		t.Run(fx.name, func(t *testing.T) {
			t.Logf("%d bytes, %d entries, %d streams, largest stream %q of %d bytes",
				len(fx.data), fx.entries, len(fx.want), fx.largest, len(fx.want[fx.largest]))

			for _, rd := range readers {
				err := verify(rd, fx)
				reason, known := knownFailures[rd.name+"/"+fx.name]
				switch {
				case err != nil && !known:
					t.Errorf("%s: %v", rd.name, err)
				case err != nil:
					t.Logf("%s: known failure (%s): %v", rd.name, reason, err)
				case known:
					t.Errorf("%s: now reads the file; remove it from knownFailures", rd.name)
				}
			}
		})
	}
}

// verify reads fx with rd from memory and checks that it gets every stream
// with the content it was written with. Streams are matched by name and
// content, not path, since some readers only list entries flat. A panic
// counts as a failure.
func verify(rd reader, fx *fixture) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()

	got := map[string]int{}
	buf := make([]byte, len(fx.want[fx.largest]))
	streams, total, err := rd.readAll(bytes.NewReader(fx.data), int64(len(fx.data)), buf, func(name string, data []byte) {
		got[contentKey(name, data)]++
	})
	if err != nil {
		return err
	}
	if streams != len(fx.want) || total != fx.total {
		return fmt.Errorf("read %d streams and %d bytes, want %d streams and %d bytes", streams, total, len(fx.want), fx.total)
	}
	for p, data := range fx.want {
		key := contentKey(path.Base(p), data)
		if got[key] == 0 {
			return fmt.Errorf("stream %q was not read with the content it was written with", p)
		}
		got[key]--
	}
	return nil
}

// contentKey identifies a stream by name and content.
func contentKey(name string, data []byte) string {
	sum := sha256.Sum256(data)
	return normalizeName(name) + "\x00" + string(sum[:])
}

func ignore(string, []byte) {}
