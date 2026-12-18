# go-rankflate

Turns a raw deflate stream into its plain text plus small side information,
and rebuilds the exact original bits from the two. Pure Go, after
grittibanzli; the alternative to preflate.

Whole streams, on every core:

```go
side, err := rankflate.AnalyzeStream(r, size, plainOut, nil) // nil: Detect, GOMAXPROCS workers, 1 MiB chunks
err = rankflate.RebuildStream(side, plainReaderAt, w, nil)
```

One goroutine parses ahead and cuts chunks at block boundaries; workers
analyze them; the plain text comes out in order. Rebuild reads each chunk's
window and plain text from the `ReaderAt` and joins the chunks' boundary bits
in order. Throughput scales nearly linearly with workers (see the SCALING
section of [BENCHMARKS.md](BENCHMARKS.md)).

Chunk by chunk, for callers that place their own cuts:

```go
p, err := rankflate.Detect(r, size, startBit, -1, window, 4096)
side, err := rankflate.Analyze(p, r, size, startBit, endBit, window, plainOut)
pending, pendingBits, err := rankflate.Rebuild(p, side, plain, window, uint(startBit&7), w)
```

A chunk is any run of blocks; it needs only the 32 KiB of plain text before
it, so chunks analyze and rebuild independently and in parallel. Rebuild
leaves the first byte's lower `leadBits` zero and returns the last byte's
pending bits: OR consecutive chunks' boundary bytes together (see
`roundTrip` in `roundtrip_test.go`). A chunk ending with the final block also
holds the bits after it up to the byte boundary.

## Method

The predictor is fed only plain text, identically in analysis and rebuild
(one code path, a range coder that encodes or decodes):

- Hash chains over 3-byte prefixes (zlib's hash) or 4-byte prefixes
  (zlib-ng's). Each chain holds the same entries as the encoder's, so
  `K` (the entries searched) equal to the encoder's `max_chain` reproduces
  its choices.
- zlib's `longest_match` and lazy rule (`MaxLazy`, `GoodLength`,
  `NiceLength`, `TooFar`, `MaxDist`), zlib's fast-level insert rule
  (`MaxInsert`), and zlib-ng's minimum length 4 and early exit.
- Coded against the prediction: literal or match, length, and distance as
  the hop count among candidates at least that long, with an escape to the
  raw distance.
- Dynamic headers are predicted with zlib's tree construction from the
  block's token counts, verbatim when that misses. Stored blocks code LEN
  (usually "as before"), padding, and nothing else. Their data is hashed
  lazily, only the last 32 KiB before the next Huffman block.
- `Detect` fits the parameters by successive halving over zlib's and
  zlib-ng's level presets, on the first MiB.

Side information starts with a version byte (`Version`), then the
parameters, the lead bit offset and a CRC-32C of the chunk's bits. Rebuild
checks that CRC, so malformed side information, or the wrong plain text or
window, gives an error and never wrong bits.

## Measurements

[BENCHMARKS.md](BENCHMARKS.md) is generated: `cd benchmarks && go run . all`
(`-toolchain 1.100.0` if the default rustc is too old for preflate-rs). Its
`corpus` section builds the corpus with `scripts/corpus.sh` and compares each
stream with the preflate-rs checkout beside this repository, recording which
commit that was. Its `go` section is this package's benchmarks; run them
alone with `RANKFLATE_CORPUS=DIR/comp go test -bench .`.
