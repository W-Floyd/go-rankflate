# TODO

- **7zip model rebuild speed.** On Go source, one core: about 20 MB/s at
  -mx=5, 11 at -mx=7, 9 at -mx=9 (35, 33 and 32 as a zlib-family fit, at
  about 10% side information). 7-Zip's own code replays about as fast.
  Options: profile `segmentAt`/`finder.at` and `solve` in
  internal/models/sevenzip, or have `MaxK` send slow settings to the zlib
  family (the model ignores it today).
- **libdeflate's parser tables never return to their pool:** core checks for an
  unexported `release()`, which no other package can satisfy.
