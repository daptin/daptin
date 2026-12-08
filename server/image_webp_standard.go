//go:build !extended

package server

import (
	"image"
	"io"

	"github.com/bep/gowebp/libwebp/webpoptions"
	"github.com/gohugoio/hugo/common/herrors"
)

func encodeWebP(_ io.Writer, _ image.Image, _ webpoptions.EncodingOptions) error {
	return herrors.ErrFeatureNotAvailable
}
