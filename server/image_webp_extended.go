//go:build extended

package server

import (
	"image"
	"io"

	"github.com/bep/gowebp/libwebp"
	"github.com/bep/gowebp/libwebp/webpoptions"
)

func encodeWebP(w io.Writer, img image.Image, options webpoptions.EncodingOptions) error {
	return libwebp.Encode(w, img, options)
}
