# TODO

- **7zip model rebuild speed.** On Go source, one core: about 20 MB/s at
  -mx=5, 11 at -mx=7, 9 at -mx=9 (35, 33 and 32 as a zlib-family fit, at
  about 10% side information). 7-Zip's own code replays about as fast.
  Options: profile `segmentAt`/`finder.at` and `solve` in
  internal/models/sevenzip, or have `MaxK` send slow settings to the zlib
  family (the model ignores it today).
- **libdeflate levels 10-12 rebuild speed.** On Go source, one core: 14, 9
  and 7 MB/s (33, 32 and 31 as a zlib-family fit, at over 10% side
  information). `near.path` and `npFinder.advance` are where to look.
- **libdeflate before v1.16, levels 10-12**, parses otherwise: 0.1-2% side
  information, but one of 16 streams tried (json, v1.6 level 10) still
  falls to the zlib family at 8.2%. An older variant would need Tables of
  its own.
