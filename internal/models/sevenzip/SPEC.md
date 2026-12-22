# 7-Zip's deflate encoder: behaviour

What a replay must reproduce, described from observation and reading, not
code. The implementation in this package is written from this file alone.
Behaviour is identical in 7-Zip 16.02 to 26.06 (eight releases compared
byte for byte), for zip and gzip alike; 4.65 and 9.20.1 differ only in a
default (see Parameters).

Lengths are 3..258 and distances 1..32768, as in RFC 1951. "Slot" is a
length or distance symbol's index, with its RFC extra bits.

## Parameters

| name | meaning | range |
|---|---|---|
| greedy | greedy parse over hash chains, else optimal parse over binary trees | bool |
| fb | fast bytes | 3..258 |
| cycles | candidates examined per search | >= 1 |
| passes | the user's pass count | >= 1 |

| -mx | greedy | fb | passes |
|---|---|---|---|
| 1-4 | yes | 32 | 1 |
| 5-6 | no | 32 | 1 |
| 7-8 | no | 64 | 3 |
| 9 | no | 128 | 10 |

`cycles` defaults to 16 + fb/2 (so 32, 48, 80 above); 4.65 and 9.20.1
default to 32 whatever fb is. Users can set each one (`-mfb`, `-mpass`,
`-mmc`, `-ma` for the parse).

`passes` gives two numbers:

| passes | depth D | refinements N |
|---|---|---|
| 1 | 1 | 1 |
| 2..10 | passes | 2 |
| > 10 | 10 | passes - 8 |

"Single-pass" means passes = 1; anything else is multi-pass.

## Match search

Every position of the input is inserted, in order, whether or not it is
searched. A position with fewer than 3 bytes left is neither inserted nor
searched (it has no matches).

Bucket of position i, with b the bytes and crc the usual reflected CRC-32
byte table (polynomial 0xEDB88320):

    ((b[i+2] | b[i]<<8) ^ crc[b[i+1]]) & 0xFFFF

Different 3-byte strings can share a bucket. They are not matches, but they
are examined and use up cycles.

A search at i compares at most L = min(fb, bytes left) bytes per candidate.
Candidates are at distance at most 32768; the first one farther ends the
search. The search examines at most `cycles` candidates. It yields pairs
(length, distance): each candidate matching longer than all before it, and at
least 3, adds a pair, so lengths and distances both rise. Reaching length L
ends the search. The stream's first byte is an ordinary candidate.

If the last pair's length is exactly fb, and fb < 258, that one match is then
extended byte by byte up to min(258, bytes left). Its length may end above fb.

**Greedy:** the candidates are the bucket's earlier positions, newest first.

**Optimal:** each bucket is a binary search tree ordered by the strings at
its positions, newest at the root. Inserting i makes it the root and splits the
old tree into strings below i's and strings above i's:

- Walk down from the old root. Compare up to L bytes. If the candidate's string
  is smaller, it and its smaller side go to i's "smaller" tree and the walk goes
  on into its larger child; otherwise the mirror image.
- If all L bytes agree, i takes over the candidate's two subtrees, the
  candidate leaves the tree, and the walk ends.
- If `cycles` candidates have been examined, or the next one is too far, the
  walk ends and whatever is below that point is dropped from the tree for good.

Searching and inserting are one walk: a searched position and one merely
inserted leave the same tree. Candidates along a walk come newest first.

*Consequence:* the pairs at a position depend only on the 32 KiB before it and
the bytes after it. Inserting the 32 KiB window rebuilds the finder exactly.

## Prices

A price table gives the cost in bits of each literal, length and distance slot.
It comes from a set of code lengths:

- literal: its code length, or 11 if it has none
- length: its slot's code length, or 11 if none, plus the slot's extra bits
- distance: its slot's code length, or 6 if none, plus the slot's extra bits

Length 258 has its own slot with no extra bits.

At the start of the stream the code lengths are 8 for each literal, 5 for each
length slot and 5 for each distance slot.

## Segments: the parse

The parse advances in segments. A segment starts at a position s, searches
positions s, s+1, ... and ends somewhere, producing tokens that cover it
exactly.

**Greedy:** search s. No pairs: a literal. Otherwise the last pair, extended.
Each token is a segment; prices are not used.

**Optimal:** a cheapest-path search over positions.

1. Search s. No pairs: one literal, end. Last length > fb: that match, end.
2. Otherwise let `reach` be the last length (relative to s), and offer every
   length from 3 to it as an edge from s, each with the *first* pair at
   least that long (the nearest distance). The literal is an edge too.
3. For c = 1, 2, ...:
   - If c = reach or c = 4096, or the search budget (below) is used up, the
     segment ends at c, with the cheapest path to c.
   - Search s+c. If its last length is > fb, the segment is the cheapest path to
     c followed by that match, ending after it.
   - Otherwise offer the literal edge from c first, then, if there are
     pairs, raise `reach` to c + last length where that is farther, and offer
     lengths 3 to the last length in ascending order, as in step 2.
   - An edge replaces the path to its target only if strictly cheaper.

*Consequence:* where segments end depends on the search alone, never on the
prices (checked: 28 file and setting pairs, two unrelated price tables each).
Only the tokens inside depend on prices.

**Search budget.** Multi-pass only: each search costs 1 + 2 x pairs, summed
since the section began. At 653,286 or more the budget is used up: the
current segment ends where it stands, and so does the parse of the current
range. Text of two or three letters at random reaches it at `-mx=7` and up
(checked: 653,287 and 650,000 give other blocks; 653,285 was not told
apart). A later pass over the same range counts from the same starting value
again.

## Sections

The input is divided into sections, each parsed from where the last ended.
A section ends at the first segment end where any of these holds:

- it covers at least 60,923 bytes
- the tokens so far number at least 7168 + 4096 x D
- the input is used up
- the budget is used up

The tokens counted are those of the section's *first* pass, so this one
condition does depend on the prices carried in. No section exceeds 65,535
bytes. Halving (below) applies to a section's bytes; each block of the stream
lies within one section, and each section is one or more whole blocks.

## Refinement and halving

Take a *range* to be a section or part of one. **Refining** a range from some
starting code lengths means: N times, parse it with prices from the current
code lengths, then build new code lengths (below) from that parse's tokens. A
range's end is fixed by its first parse (for a part: the first segment end at
or past its target size); later passes parse the same bytes.

1. The section is refined from the carried code lengths.
2. A range may be halved, if it is less than D-1 halvings deep, its last parse
   had at least 128 tokens, and both parts have at least 64 bytes. The first
   part's target size is half the range's bytes, rounded down; the second part is
   the rest. Both parts are refined from the *range's* refined code lengths (the
   second does not see the first's). Each may be halved in turn.
3. A range not halved is one block of the stream:
   - *stored*: its bytes. Always one stored block.
   - *fixed*: parsed once more with prices from the fixed code's lengths
     (RFC 1951: 8, 9 and 7 or 8 bits; distances 5). Multi-pass only, and only if
     its last parse had at most 256 tokens.
   - *dynamic*: in multi-pass, refined **once more** (one parse and one set of code
     lengths) from its own refined code lengths; that parse's tokens are the
     block's and those code lengths its header's. In single-pass, the
     refinement's own parse and code lengths are used as they are.

**Carried code lengths.** The next section starts from the section's own code
lengths, as its refinement left them, not from its parts'. In single-pass that
is so even if the section was stored. The one exception: a multi-pass section
that was a single dynamic block carries that block's final code lengths.

So:
- single-pass: each section is one block, parsed once, priced by the code
  lengths of the section before. If that was dynamic, they are in its header.
- greedy: refinement changes nothing; only halving has any effect.

The encoder chooses halving and block type by comparing exact bit costs. A
replay does not need to: the block type is in the stream, and given a range's
end, a block that ends there is that range, and one that ends earlier means the
range was halved. Following only the halvings used visits a range's ancestors
and itself, not the whole tree. A block that ends anywhere else is not
explained by the current section.

## Code lengths

From the token counts of a parse, end-of-block counted once, over 288
literal/length and 32 distance symbols. The length limit depends on the number of
tokens, end-of-block not counted:

| tokens | limit |
|---|---|
| > 18000 | 12 |
| > 7000 | 11 |
| > 2000 | 10 |
| otherwise | 9 |

The same limit serves both codes. The construction is the one this repository
has as `HuffmanLengths` in internal/core (compared on 120,000 count
sets: no difference), including its rule for fewer than two used symbols.

## Dynamic header

- HLIT: up to the last literal/length symbol with a code, at least 257.
- HDIST: up to the last distance symbol with a code, at least 1.
- The two sequences are run-length coded **separately**: no run crosses from
  literal/length to distance lengths.
- Zeros: runs are taken 138 at a time. A piece of 11 or more is symbol 18, 3 to
  10 is symbol 17, 1 or 2 is written out.
- A nonzero length: a run's first piece is at most 7 long. With 4 or more
  it is the length then symbol 16 for the rest; with fewer it is written out.
  Later pieces of the same run are at most 6 long: 3 or more is one symbol 16,
  fewer are written out.
- The code length code is built the same way with limit 7. HCLEN: up to the last
  used in RFC order, at least 4.

## Starting mid-stream

With the 32 KiB before a chunk, only two things are unknown:

- **The carried code lengths.** Greedy does not use them. In single-pass
  optimal only the chunk's first block is affected. In multi-pass the effect
  fades over the first few sections (typically 1-2% of tokens mispredicted per
  section until exact, 3-6 sections; one file reached 22% in the first).
- **Whether the chunk starts a section.** Multi-pass only, as a cut can fall
  between a section's parts. Those parts, and a section the chunk's end cuts,
  cannot be replayed from the section down. Parsing such a block with prices
  from *its own* header's code lengths mispredicts about 0.02-0.4% of tokens in
  multi-pass, but 3-10% in single-pass. The previous block's code lengths are
  far worse in multi-pass.

A buffer that ends where a section ends gives the same parse as one that goes
on (checked), so a chunk's end needs no care when it is also a section's.
