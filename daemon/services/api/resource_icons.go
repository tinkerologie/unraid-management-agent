package api

import (
	"context"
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
//	@Failure		503				{object}	dto.Response	"Docker container information unavailable"
//	@Router			/docker/{id}/icon [get]
func (s *Server) handleDockerIcon(w http.ResponseWriter, r *http.Request) {
	ref := mux.Vars(r)["id"]
	// An exact cached ID or name needs no Engine round trip; dashboards fetch
	// every container's icon on load.
	if lib.ValidateContainerRef(ref) == nil {
		for _, cached := range s.GetDockerCache() {
			if cached.ID == ref || cached.FullID == ref || cached.Name == ref {
				s.serveResourceIcon(w, r, cached.LocalIconPath)
				return
			}
		}
	}
	// Otherwise resolve the container as GET /docker/{id} does (unique ID
	// prefixes and containers not yet collected).
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	live, err := s.liveDockerContainer(ctx, ref)
	if err != nil {
		respondJSON(w, http.StatusServiceUnavailable, dto.Response{
			Success: false, Message: "Docker container information unavailable", Timestamp: time.Now(),
		})
		return
	}
	path := ""
	if live != nil {
		path = live.info.LocalIconPath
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
	if lib.ValidateVMName(id) == nil {
		for _, vm := range s.GetVMsCache() {
			if vm.ID == id || vm.Name == id {
				path = vm.LocalIconPath
				break
			}
		}
	}
	s.serveResourceIcon(w, r, path)
}

// serveResourceIcon revalidates the collected icon path and serves its bytes.
// A matching validator for an unchanged file is answered without reading it.
func (s *Server) serveResourceIcon(w http.ResponseWriter, r *http.Request, path string) {
	if path == "" {
		respondIconNotFound(w)
		return
	}
	ifNoneMatch := r.Header.Get("If-None-Match")
	if hash, ok := s.resourceIcons.Digest(path); ok && etagMatches(ifNoneMatch, `"`+hash+`"`) {
		setIconHeaders(w, hash)
		w.WriteHeader(http.StatusNotModified)
		return
	}
	asset, err := s.resourceIcons.Read(path)
	if err != nil {
		respondIconNotFound(w)
		return
	}
	setIconHeaders(w, asset.Hash)
	if etagMatches(ifNoneMatch, `"`+asset.Hash+`"`) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	header := w.Header()
	header.Set("Content-Type", asset.ContentType)
	header.Set("Content-Length", strconv.Itoa(len(asset.Data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(asset.Data)
}

func setIconHeaders(w http.ResponseWriter, hash string) {
	header := w.Header()
	header.Set("ETag", `"`+hash+`"`)
	header.Set("Cache-Control", "private, max-age=3600")
	header.Set("X-Content-Type-Options", "nosniff")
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
