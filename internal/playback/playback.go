// Package playback re-exports teseecore/playback.
//
// The implementation lives in the shared teseecore module
// (../teseecore relative to this repo) so Tesea and Teseo share
// one copy. This alias shim keeps existing playback.* call sites
// unchanged; new code may import teseecore/playback directly.
// Type aliases preserve identity (methods, interfaces, errors).
package playback

import core "github.com/cpx8906115/teseecore/playback"

type (
	Decision      = core.Decision
	DriveResolver = core.DriveResolver
	MappedPath    = core.MappedPath
	MappingRule   = core.MappingRule
	Options       = core.Options
	Resolver      = core.Resolver
	Settings      = core.Settings
	WarmStats     = core.WarmStats
)

const (
	ActionFailed          = core.ActionFailed
	ActionProxy           = core.ActionProxy
	ActionRedirect        = core.ActionRedirect
	BrowserUA             = core.BrowserUA
	Drive115              = core.Drive115
	DriveGuangya          = core.DriveGuangya
	DriveHTTP             = core.DriveHTTP
	KeyGuangyaAccessToken = core.KeyGuangyaAccessToken
	KeyGuangyaRefreshTok  = core.KeyGuangyaRefreshTok
	KeyGuangyaSession     = core.KeyGuangyaSession
	KeyMappingsJSON       = core.KeyMappingsJSON
	KeyP115Cookie         = core.KeyP115Cookie
	KeyPrefetchNext       = core.KeyPrefetchNext
	KeyScanWarmGuangya    = core.KeyScanWarmGuangya
	KeyUAFixed            = core.KeyUAFixed
	KeyUAStrategy         = core.KeyUAStrategy
	KeyURLCacheExpire     = core.KeyURLCacheExpire
)

var (
	DefaultMappings = core.DefaultMappings
	IsHTTPURL       = core.IsHTTPURL
	MapSource       = core.MapSource
	New             = core.New
	NewWithOptions  = core.NewWithOptions
	ParseMappings   = core.ParseMappings
)
