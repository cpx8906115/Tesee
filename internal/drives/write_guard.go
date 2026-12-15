//go:build drives_readonly

package drives

// Tesea needs the full teseecore/drives write API; building it
// with -tags drives_readonly (Teseo's tag) would silently drop
// transfer/upload/delete paths, so fail loudly instead.
const _ = tesea_must_not_use_drives_readonly_tag
