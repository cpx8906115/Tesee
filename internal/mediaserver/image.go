package mediaserver

import (
	"net/http"

	"github.com/cpx8906115/Tesee/core/imagex"
)

// Image serving (size params, TMDB redirect, thumbnail cache)
// lives in the shared core/imagex module.

// serveImageFile is imagex.ServeFile with this service's logger.
func (s *Service) serveImageFile(w http.ResponseWriter, r *http.Request, storedPath string) {
	imagex.ServeFile(w, r, storedPath, s.log)
}
