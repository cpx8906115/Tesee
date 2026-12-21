package mediaserver

import "github.com/cpx8906115/Tesee/core/mediaparse"

// Filename parsing lives in the shared core/mediaparse module;
// these aliases keep scanner/emby call sites in this package
// unchanged. Parsed is an alias, so values are identical types.
type Parsed = mediaparse.Parsed

var (
	ParseName      = mediaparse.ParseName
	SeasonDirNo    = mediaparse.SeasonDirNo
	isVideoFile    = mediaparse.IsVideoFile
	isAudioFile    = mediaparse.IsAudioFile
	isStrmFile     = mediaparse.IsStrmFile
	containerOf    = mediaparse.ContainerOf
	parseAudioName = mediaparse.ParseAudioName
)
