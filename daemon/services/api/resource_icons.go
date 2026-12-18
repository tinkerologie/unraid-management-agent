package api

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/mux"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
)

// handleDockerIcon godoc
//
//	@Summary		Get Docker container icon
//	@Description	Serve the container's locally cached Unraid icon. Only raster images from Docker Manager's icon caches are served. Use icon_url from the container payload when has_local_icon is absent.
//	@Tags			Docker
//	@Produce		png
//	@Produce		jpeg
//	@Produce		gif
//	@Produce		image/webp
//	@Produce		image/x-icon
//	@Param			id				path		string	true	"Container ID or name"
//	@Param			If-None-Match	header		string	false	"ETag from a previous response"
//	@Success		200				{file}		binary	"Icon image"
//	@Success		304				"Icon unchanged"
//	@Failure		404				{object}	dto.Response	"Container or local icon not found"
//	@Router			/docker/{id}/icon [get]
func (s *Server) handleDockerIcon(w http.ResponseWriter, r *http.Request) {
	ref := mux.Vars(r)["id"]
	path := ""
	if lib.ValidateContainerRef(ref) == nil {
		for _, container := range s.GetDockerCache() {
			if container.ID == ref || container.FullID == ref || container.Name == ref {
				path = container.LocalIconPath
				break
			}
		}
	}
	s.serveResourceIcon(w, r, path)
}

// handleVMIcon godoc
//
//	@Summary		Get VM icon
//	@Description	Serve the VM's Unraid OS or custom icon. Only raster images from VM Manager's built-in and user icon directories are served.
//	@Tags			VMs
//	@Produce		png
//	@Produce		jpeg
//	@Produce		gif
//	@Produce		image/webp
//	@Produce		image/x-icon
//	@Param			id				path		string	true	"VM ID or name"
//	@Param			If-None-Match	header		string	false	"ETag from a previous response"
//	@Success		200				{file}		binary	"Icon image"
//	@Success		304				"Icon unchanged"
//	@Failure		404				{object}	dto.Response	"VM or local icon not found"
//	@Router			/vm/{id}/icon [get]
func (s *Server) handleVMIcon(w http.ResponseWriter, r *http.Request) {
	id := mux.Vars(r)["id"]
	path := ""
	for _, vm := range s.GetVMsCache() {
		if vm.ID == id || vm.Name == id {
			path = vm.LocalIconPath
			break
		}
	}
	s.serveResourceIcon(w, r, path)
}

// serveResourceIcon revalidates the collected icon path and serves its bytes.
func (s *Server) serveResourceIcon(w http.ResponseWriter, r *http.Request, path string) {
	if path == "" {
		respondIconNotFound(w)
		return
	}
	asset, err := s.resourceIcons.Read(path)
	if err != nil {
		respondIconNotFound(w)
		return
	}
	etag := `"` + asset.Hash + `"`
	header := w.Header()
	header.Set("ETag", etag)
	header.Set("Cache-Control", "private, max-age=3600")
	header.Set("X-Content-Type-Options", "nosniff")
	if etagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	header.Set("Content-Type", asset.ContentType)
	header.Set("Content-Length", strconv.Itoa(len(asset.Data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(asset.Data)
}

// etagMatches applies the weak comparison If-None-Match requires.
func etagMatches(ifNoneMatch, etag string) bool {
	for candidate := range strings.SplitSeq(ifNoneMatch, ",") {
		candidate = strings.TrimSpace(candidate)
		if candidate == "*" || strings.TrimPrefix(candidate, "W/") == etag {
			return true
		}
	}
	return false
}

func respondIconNotFound(w http.ResponseWriter) {
	respondJSON(w, http.StatusNotFound, dto.Response{
		Success:   false,
		Message:   "Icon not found",
		Timestamp: time.Now(),
	})
}
