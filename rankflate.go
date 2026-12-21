// Package rankflate turns a raw deflate stream into its plain text plus
// side information, and rebuilds the exact original bits from the two.
//
// A predictor fed only plain text, a replay of the encoder's match finder
// and parse (zlib's, zlib-ng's, libdeflate's or Go's), guesses each token;
// the side information range-codes how the stream differs from the
// guesses. Streams are cut into chunks at
// block boundaries; each chunk needs only the 32 KiB of plain text before it,
// so chunks analyze and rebuild independently.
package rankflate

// Files: model.go is the coder every predictor shares (block layout,
// tokens against a prediction, headers); params.go and format.go the
// parameters and the chunk header; parse.go the parsed chunk; detect.go
// fitting; api.go and stream.go the chunk and stream APIs. The predictors
// are by family: zlib_* (model 0, the chains, lazy rule and trees),
// go_* (model 1), libdeflate_* (model 2) and zlibng_* (model 3),
// registered in models.go.
