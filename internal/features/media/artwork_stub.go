//go:build !darwin || !cgo

package media

func transcodeArtwork(raw []byte, rawMime string, maxDim, quality int) ([]byte, string, error) {
	return transcodeArtworkFallback(raw, rawMime, maxDim, quality)
}
