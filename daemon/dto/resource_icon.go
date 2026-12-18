package dto

// ResourceIcon describes the Unraid icon of a container or VM. All fields are
// optional: consumers use their own fallback icon when none is reported.
type ResourceIcon struct {
	// IconURL is a validated external http(s) icon URL without credentials.
	IconURL string `json:"icon_url,omitempty" example:"https://example.com/icons/plex.png"`
	// HasLocalIcon reports a validated local icon served by the resource's icon endpoint.
	HasLocalIcon bool `json:"has_local_icon,omitempty" example:"true"`
	// IconHash is a short SHA-256 digest of the local icon, used as its ETag and for cache busting.
	IconHash string `json:"icon_hash,omitempty" example:"c0ffee00c0ffee00"`
	// LocalIconPath locates the validated local icon on the server. It is never published.
	LocalIconPath string `json:"-"`
}
