# Benchmarks

[reader_test.go](reader_test.go) and [writers_test.go](writers_test.go)
compare reading and writing compound files with this package and five other
Go libraries:

- [`b0r1ssh/cfb`](https://github.com/b0r1ssh/cfb) (this package, MIT): reads
  and writes
- [`richardlehane/mscfb`](https://github.com/richardlehane/mscfb)
  (Apache-2.0): reads
- [`abemedia/go-cfb`](https://github.com/abemedia/go-cfb) (MIT): reads and
  writes
- [`asalih/go-mscfb`](https://github.com/asalih/go-mscfb) (MIT): reads
- [`Velocidex/go-mscfb`](https://github.com/Velocidex/go-mscfb) (Apache-2.0):
  reads
- [`extrame/ole2`](https://github.com/extrame/ole2) (Apache-2.0): reads

Each benchmark case opens a file and reads every stream in it, or builds a
file and writes it, using that library's own public API the way its
documentation shows ([readers_test.go](readers_test.go)), so the numbers
reflect realistic end-to-end usage rather than an internal fast path. Before
timing starts, the harness asserts that every reader gets every stream with
the content it was written with, and that what every writer produces reads
back as the tree it was given, so the comparison is apples to apples.

This harness lives in its own Go module so these benchmark-only dependencies
never affect this package's Go version or dependency set.

## Files

The files are generated with this package's writer when the benchmarks
start, so the repository holds no binary test data:

| File | Size | Entries | Streams | Largest stream | Shape |
| --- | ---: | ---: | ---: | ---: | --- |
| `msg` | 1.6 MB | 457 | 438 | 406 kB | An Outlook message: property streams of up to 1 kB in the root and in 12 recipient and 6 attachment storages, and 6 attachments of 20 to 420 kB. |
| `many-streams` | 3.7 MB | 2,020 | 2,000 | 3.1 kB | 2,000 streams under 4 kB, all in the mini stream, spread over 20 storages. |
| `large` | 16.9 MB | 3 | 3 | 16.8 MB | A big workbook: one 16 MiB stream and two property set streams. |
| `large-fragmented` | 16.9 MB | 3 | 3 | 16.8 MB | `large` with the sectors of its 16 MiB stream in random order. |

This package's writer stores each stream in one contiguous run of sectors,
which a reader can fetch in a single read. Files that applications have
modified in place are often not laid out that way, so `large-fragmented` shuffles
the sectors of each stream and rewrites the FAT to match: it shows how readers
do when the sectors of a stream are out of order in the file.

## What is timed

- `BenchmarkReadAllStreams` opens each file from disk and reads every stream
  whole into a buffer reused across streams, so memory figures reflect the
  readers, not the destination.
- `BenchmarkWrite` builds each file's tree from content already in memory and
  writes it to an in-memory buffer reused across runs. `large-fragmented` is
  left out: its tree is the same as `large`.

Throughput counts the bytes of stream content read or written.

## Running

From the repository root:

```sh
cd benchmarks
go test -run '^$' -bench . -benchmem -benchtime=10x -count=5
```

## Results

Measured on an Apple M2 (`darwin/arm64`), `-benchtime=10x -count=5`; values
are the median of the 5 runs. Results will vary by machine; re-run locally
for your own numbers.

### Reading

| File | Reader | Time/op | Throughput | Memory/op | Allocs/op |
| --- | --- | ---: | ---: | ---: | ---: |
| `msg` | `b0r1ssh/cfb` | 491.3 µs | 3,015.8 MB/s | 209.6 kB | 842 |
| `msg` | `abemedia/go-cfb` | 1.8 ms | 841.6 MB/s | 185.8 kB | 1,926 |
| `msg` | `richardlehane/mscfb` | 4.9 ms | 301.0 MB/s | 281.3 kB | 8,179 |
| `msg` | `Velocidex/go-mscfb` | 5.6 ms | 263.6 MB/s | 1.2 MB | 8,098 |
| `msg` | `asalih/go-mscfb` | 25.4 ms | 58.5 MB/s | 21.4 MB | 87,641 |
| `msg` | `extrame/ole2` | cannot read it | | | |
| `many-streams` | `b0r1ssh/cfb` | 1.6 ms | 1,993.7 MB/s | 824.8 kB | 4,061 |
| `many-streams` | `abemedia/go-cfb` | 3.2 ms | 977.6 MB/s | 990.0 kB | 8,225 |
| `many-streams` | `richardlehane/mscfb` | 25.2 ms | 123.7 MB/s | 1.8 MB | 62,889 |
| `many-streams` | `asalih/go-mscfb` | 1.0 s | 3.0 MB/s | 5.0 GB | 1,110,088 |
| `many-streams` | `Velocidex/go-mscfb` | cannot read it | | | |
| `many-streams` | `extrame/ole2` | cannot read it | | | |
| `large` | `b0r1ssh/cfb` | 3.0 ms | 5,570.8 MB/s | 179.7 kB | 26 |
| `large` | `abemedia/go-cfb` | 3.9 ms | 4,312.6 MB/s | 339.7 kB | 31 |
| `large` | `extrame/ole2` | 30.9 ms | 543.5 MB/s | 1.5 MB | 1,513 |
| `large` | `asalih/go-mscfb` | 225.0 ms | 74.6 MB/s | 1.0 GB | 111,961 |
| `large` | `richardlehane/mscfb` | 515.8 ms | 32.5 MB/s | 668.7 kB | 32,810 |
| `large` | `Velocidex/go-mscfb` | cannot read it | | | |
| `large-fragmented` | `b0r1ssh/cfb` | 5.1 ms | 3,294.5 MB/s | 516.8 kB | 32 |
| `large-fragmented` | `abemedia/go-cfb` | 19.4 ms | 866.2 MB/s | 4.6 MB | 54 |
| `large-fragmented` | `extrame/ole2` | 31.3 ms | 536.5 MB/s | 1.5 MB | 1,513 |
| `large-fragmented` | `richardlehane/mscfb` | 31.9 ms | 526.3 MB/s | 668.7 kB | 32,810 |
| `large-fragmented` | `asalih/go-mscfb` | 290.3 ms | 57.8 MB/s | 1.0 GB | 111,961 |
| `large-fragmented` | `Velocidex/go-mscfb` | cannot read it | | | |

### Writing

| File | Writer | Time/op | Throughput | Memory/op | Allocs/op |
| --- | --- | ---: | ---: | ---: | ---: |
| `msg` | `b0r1ssh/cfb` | 209.6 µs | 7,068.7 MB/s | 547.9 kB | 2,213 |
| `msg` | `abemedia/go-cfb` | 614.7 µs | 2,410.6 MB/s | 2.0 MB | 1,967 |
| `many-streams` | `b0r1ssh/cfb` | 784.8 µs | 3,967.5 MB/s | 2.2 MB | 8,616 |
| `many-streams` | `abemedia/go-cfb` | 3.6 ms | 875.0 MB/s | 8.9 MB | 8,261 |
| `large` | `abemedia/go-cfb` | 504.7 µs | 33,242.4 MB/s | 48.1 kB | 29 |
| `large` | `b0r1ssh/cfb` | 582.0 µs | 28,827.6 MB/s | 349.1 kB | 36 |

## Files some readers cannot read

`TestReadersAgree` expects these failures, listed in `knownFailures` in
[reader_test.go](reader_test.go), and the benchmarks skip them. The files
themselves are valid: at least four other readers read each of them in full.

| Reader | Files | Cause |
| --- | --- | --- |
| `Velocidex/go-mscfb` | `many-streams` | It stops following any sector chain after 1,024 sectors (`MAX_SECTORS`), which cuts the file's mini stream of over 3 MB short. |
| `Velocidex/go-mscfb` | `large`, `large-fragmented` | It skips one FAT sector listed in each DIFAT sector, so a file over about 7 MB loses part of its FAT. It would also stop the 16 MiB stream after 1,024 sectors (512 KiB). |
| `extrame/ole2` | `msg`, `many-streams` | It builds the mini FAT from the first mini FAT sector only, so small streams past the first 127 mini sectors are read wrong. |
