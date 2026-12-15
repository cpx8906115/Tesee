package mediaserver

import (
	"net/http"

	"github.com/cpx8906115/teseecore/imagex"
)

// Image serving (size params, TMDB redirect, thumbnail cache)
// lives in the shared teseecore/imagex module; these aliases keep
// existing call sites and tests unchanged. Type alias preserves
// identity; SizeReq fields are the exported W/H/Quality/Format.
type imageSizeReq = imagex.SizeReq

const maxThumbDim = imagex.MaxThumbDim

var (
	parseImageSize   = imagex.ParseSize
	targetDims       = imagex.TargetDims
	resolveImagePath = imagex.ResolvePath
)

// serveImageFile is imagex.ServeFile with this service's logger.
func (s *Service) serveImageFile(w http.ResponseWriter, r *http.Request, storedPath string) {
	imagex.ServeFile(w, r, storedPath, s.log)
}
