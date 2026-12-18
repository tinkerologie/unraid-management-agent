# Serve resource icons local-first from allowlisted raster files

Decision recorded 2026-12-18 (#398).

Container and VM payloads carry optional `icon_url`, `has_local_icon` and `icon_hash` fields over REST
and WebSocket. `GET /docker/{id}/icon` and `GET /vm/{id}/icon` serve the local icon bytes behind the
standard API authentication. Consumers prefer the local icon and fall back to `icon_url`. VM icons are
local Unraid files, and offline or LAN-only dashboards cannot load external Docker icons.

The agent reads icons only from Docker Manager's RAM and persistent icon caches and from VM Manager's
built-in and user template image directories. It resolves symlinks before checking containment and
rejects other paths. It serves files of at most 2 MiB whose sniffed type is PNG, JPEG, WebP, GIF or ICO.
SVG is never served: an unsanitized SVG on a consumer's origin, such as Home Assistant, could run script.
Native Unraid icons are raster files.

The agent follows Docker Manager and VM Manager selection rules. It suppresses their generic
`question.png` and `default.png` fallbacks, so consumers show their own generic icon. A container reports
a local icon only when it has a configured icon, from its label or, without a label, its native user
template. A VM without a template icon receives `windows.png` for a `localtime` clock offset and
`linux.png` otherwise. The agent never downloads icons. Docker Manager maintains its own cache.

## Consequences

`icon_hash` is a 16-character SHA-256 prefix of the file contents and is the quoted `ETag`. Endpoints
revalidate the collected path on every request. A changed file therefore serves fresh bytes and a new
`ETag` before the next collection updates `icon_hash`. `icon_url` accepts only `http` or `https` URLs
with a host and without credentials.

## Considered options

- External URLs only: VM icons and offline Docker icons would be unavailable.
- Serving SVG from disk: rejected for the stored cross-site scripting risk above.
- Plugin and other Unraid UI icons: out of scope for this decision.

## Evidence

- [Resource icon resolver](../../daemon/services/resourceicon/resolver.go)
- [Icon endpoints](../../daemon/services/api/resource_icons.go)
- [Unraid Docker Manager icon cache (`getIcon`)](https://github.com/unraid/webgui/blob/master/emhttp/plugins/dynamix.docker.manager/include/DockerClient.php)
- [Unraid VM Manager icon selection (`domain_get_icon_url`)](https://github.com/unraid/webgui/blob/master/emhttp/plugins/dynamix.vm.manager/include/libvirt.php)
