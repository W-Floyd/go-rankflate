# go-rankflate

Turns a raw deflate stream into its plain text plus small side information
and an index, and rebuilds the exact original bytes from them, whole or a
range of chunks at a time. Pure Go, after grittibanzli; the alternative to
preflate.

```go
// Analysis: plain text and side information stream out in order.
res, err := rankflate.AnalyzeStream(ctx, r, size, plainW, sideW, &rankflate.Options{
	Verify:  true, // check every chunk on its worker, a few percent of CPU
	MaxSide: 0.02, // give up early (ErrTooCostly) past 2% of the stream
})
idx := res.Index.Encode() // store apart; res.Index.End is the stream's length

// Rebuild everything, or chunks from..to-1 given the 32 KiB before them.
var x rankflate.Index
err = x.Parse(idx)
err = rankflate.RebuildStream(ctx, &x, plainR, sideR, w, nil)
err = rankflate.RebuildChunks(ctx, &x, from, to, window, plainR, sideR, w, nil)
```

- **Chunks.** A chunk ends at the first block boundary `ChunkSize` (1 MiB)
  or more past its start. Cuts depend only on the stream and `ChunkSize`, so
  side information and index are byte-identical whatever `Workers` is.
  rapidgzip decodes the stream once, in parallel, and hands over each
  block's tokens with its plain text; workers encode chunks; at most
  2×`Workers` are in flight.
- **Bytes.** Chunk k owns the stream's bytes from its `Byte` up to the next
  chunk's; a byte two chunks share is the later chunk's, whose side
  information holds the earlier chunk's bits of it. Each chunk's side
  information carries a CRC-32C of the bytes it owns, so a range rebuild
  checks only what it reads; wrong side information or plain text gives an
  error, never wrong bytes reported as right.
- **The stream** may end before `size`: what follows its final block (a
  gzip trailer, another member) is not read; `Index.End` is its length.
- **Memory** is about 12×`Workers`×`ChunkSize` plus rapidgzip's read-ahead,
  whatever the stream's size. One deflate block larger than `ChunkSize`
  makes its chunk as large; `MaxChunk` fails such a stream with
  `ErrChunkTooLarge`.
- **Concurrency.** Chunks, and Detect, run on a `Pool` (`Options.Pool`,
  default `DefaultPool()`, GOMAXPROCS wide) shared by every call given it:
  at most its limit run at once and its limit more wait queued, each call
  at most its `Workers`; goroutines start only while work waits. Calls in
  parallel then hold at most 2×limit chunks in work plus the one each is
  reading, so their memory is bounded by the pool and the number of calls,
  not calls×`Workers`. rapidgzip's own pool (`gzip.SetWorkerLimit`) bounds
  decoding.
- **Speed against size.** Exactness needs the encoder's search replayed in
  full: for gzip -6 to -9 that search is most of the CPU. `MaxK` caps it:
  `MaxK: 32` gives side information of about 3-4% of the stream instead of
  0.1%, at 1.4-1.7× less CPU in analysis and rebuild (BENCHMARKS.md, MAXK).
  A mode coding tokens without any search was built and measured: hashing,
  coding and decoding, which every mode pays, are half of replay's cost,
  and at equal CPU a capped replay gives a third of its side information.
- **Judging a stream first.** `Estimate` fits the parameters on the first
  MiB and forecasts the side information's share; `MaxSide` stops a full
  analysis as soon as it passes a bound. A `Priors` entry that turns out
  not to suit the stream is dropped for Detect's fit within the first
  16 MiB; past that, `MaxSide` gives `ErrPriorTooCostly`, worth a retry
  without `Priors`.
- **Progress, cancellation.** `Options.Progress` is a `*Progress` to poll
  (`Snapshot`: phase, bytes done of total, chunks, busy workers); the
  context cancels. A chunk's plain text that its tokens or the stream's
  stored bytes contradict fails it (`ErrPlainMismatch`). `Result` reports the parameters,
  chunk count, side bytes and the plain text in stored blocks.

The chunk API underneath, for callers that place their own cuts:
`Detect`, `Analyze(p, r, size, startBit, endBit, window, plain)` and
`Rebuild(p, side, plain, window, w)`.

## Format

`Version` (1) is the first byte of each chunk's side information and of an
encoded `Index`. It is frozen: side information and indexes at Version V
rebuild with every later release that still claims V. `testdata/golden`
holds vectors (zlib, zlib-ng, libdeflate, 7-Zip, compress/flate, stored)
that `TestGolden` rebuilds; it also requires analysis to give the same bytes
again, for content-addressed stores. Each chunk's header carries its
parameters, so a range rebuild never needs chunk 0.

## Method

The predictor is fed only plain text, identically in analysis and rebuild
(one code path over a range coder that encodes or decodes):

- Hash chains over 3-byte prefixes (zlib's hash) or 4-byte ones
  (zlib-ng's), holding the same entries as the encoder's, so `K` (entries
  searched) equal to the encoder's `max_chain` reproduces its choices.
- zlib's `longest_match` and lazy rule (`MaxLazy`, `GoodLength`,
  `NiceLength`, `TooFar`, `MaxDist`), its fast-level insert rule
  (`MaxInsert`), and zlib-ng's minimum length 4 and early exit.
- Coded against the prediction: literal or match, length, and distance as
  the hop count among candidates at least that long, with an escape to the
  raw distance.
- Dynamic headers predicted with zlib's tree construction from the block's
  token counts, verbatim when that misses. Stored blocks cost their LEN
  (usually "as before") and padding; their data is hashed lazily, only the
  last 32 KiB before the next Huffman block.
- `Detect` fits the parameters by successive halving over zlib's and
  zlib-ng's level presets on the first MiB.

### Models

The above is model 0, the zlib family. Detect gives zlib-family streams
**zlib-exact** (ID 4) instead: the same predictor and parameters, but a
block's token count is followed by one bit when every token is the
prediction, else by how many of its first tokens are, the rest coded as
above. Model 0 pays a fraction of a bit per token; a block of a zlib,
gzip, pigz or zlib-ng stream mostly costs one bit. It also never predicts
a match at the stream's first byte, which zlib's window cannot hold. `Params.Model` selects another
predictor family, a package under internal/models registering itself with
internal/core from init (`Model`: an ID frozen in each
chunk's header, a recognizer, a block coder). `Detect` first replays the
start of the stream through each recognizer: a clean hit is taken without
the zlib family's search, a near one races it on the sample.

- **go-table** (ID 1) runs Go's compress/flate encoders on the plain text,
  with its Huffman code construction for the dynamic headers.
  `Params.Table` picks the encoder: 0 the newer BestSpeed and 1 the
  original one (ported), 2 to 9 compress/flate's levels 2 to 9 as of
  go1.27 (vendored in internal/models/gotable/goflate: levels 2-6 are
  klauspost/compress's, so its streams fit too), 10 to 17 its levels 2 to
  9 as go1.8 to go1.26 wrote them (vendored in goflateclassic). `go
  generate` re-vendors them from the toolchains their packages pin. The
  writer hands its block writer pieces, 65535 input bytes at go1.27's
  levels 1-6, 32768 tokens at its 7-9 and 16384 at go1.8-1.26's 2-9 (the
  last two simulated over the chunk at once); a block is coded as such
  pieces, a piece costing one bit when its tokens are as predicted (a few
  bytes per stream), else the tokens that differ are coded by the
  zlib-family predictor. A chunk starts from the encoder's state rebuilt
  out of the 32 KiB window, which is approximate: a fast encoder's scan,
  thrown out of phase by the lost history, can stay so for several pieces
  until a chance resynchronization.
- **zlib-ng-slow** (ID 3) is zlib-ng's level 9: zlib's lazy rule and
  hash without `TOO_FAR`, over zlib-ng's `longest_match_slow`, which walks
  the chain of the match's position with the farthest head. Detect races
  it when the zlib family fits level 9. Its blocks are coded as
  zlib-exact's.
- **libdeflate** (ID 2) replays libdeflate's (v1.27) parse, `Params.Table`
  being the level, 1 to 12: level 1's hash table of two-entry buckets, levels
  2 to 9's hash chains with their greedy, lazy or two-step lazy rule
  and the minimum length libdeflate adapts to the block's literals; and its
  own Huffman code construction for the dynamic headers. A block whose
  tokens are the replay's costs one bit, plus its token count above level 1
  (level 1's block ends are predicted). Every position is inserted, so a
  chunk's start rebuilt from the window is exact, but for level 1's slide
  of its table, whose phase a chunk does not know. Levels 10 to 12 (as of
  v1.19, nearly so back to v1.16; before that they parse otherwise, and
  mostly fit at about 1%) replay its near-optimal parse: every match its binary trees
  offer, the block's end by its splitting heuristic, looking past the end
  and back, and the cheapest path, repriced over up to 10 passes. A block
  costs one bit for its end and one for its tokens. The first of a chunk
  starts from prices the chunk does not know, so it codes its own code
  lengths first, if they predict it better: about 100 bytes per chunk.
- **7zip** (ID 5) replays 7-Zip's deflate encoder, at every level and with
  any `-mfb`, `-mpass` (to 15), `-mmc` or `-ma`, from the description in
  internal/models/sevenzip/SPEC.md: its greedy parse over hash chains, or
  its cheapest-path parse over binary trees, priced by the code lengths of
  the parse before it; its sections, refined and halved; and its headers.
  `Params` hold the passes (`Table`), cycles (`K`), fast bytes
  (`NiceLength`) and the parse (`MaxLazy`, 1 for the optimal one). A block
  whose tokens are the replay's costs one bit, plus one per halving that
  led to it. A chunk does not know the code lengths carried into it, nor
  whether it starts a section: it guesses the lengths from the window, and
  codes a block missed for that by its own header first, which prices it,
  then where its tokens are not the cheapest, about 100 bytes per chunk.
  The settings a sample does not tell apart are taken as the presets'.
  `MaxK` does not cap it, or libdeflate's: a shorter search moves the ends
  of the parse's segments, and every price after them.

### Why Verify

Analysis and rebuild run one model, so encoder and decoder cannot disagree
on a prediction; the fuzz target and the round-trip tests (every corpus
stream from compress/flate, gzip, pigz, libdeflate, 7-Zip and zlib-ng, cut
at random block boundaries, every block a chunk of its own, corrupted side
information) back that. `Verify` checks the rest at a few percent of
CPU: the blocks written back must give the stream's bytes, and every hop
count must decode back to its distance (`FuzzHops` checks that step on its
own). `VerifySample` N also rebuilds every Nth chunk, the first and the
last in full, for callers that delete the original; BENCHMARKS.md's SCALING
section gives the costs.

## Measurements

[BENCHMARKS.md](BENCHMARKS.md) is generated: `cd benchmarks && go run . all`
(`-toolchain 1.100.0` if the default rustc is too old for preflate-rs). Its
sections: `go` (package benchmarks), `corpus` (side information and speed
per stream against the preflate-rs checkout beside this repository,
recording its commit), `scaling` (1-16 workers, with and without Verify),
`chunksize` (side information against chunk size), `large` (a GiB-scale
stored-heavy gzip: time and peak RSS by workers), `small` (archive members
of 1-256 KiB: bytes and time per stream against preflate-rs). `scripts/corpus.sh` builds
the corpus.
