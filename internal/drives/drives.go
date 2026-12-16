// Package drives re-exports core/drives.
//
// The implementation lives in the shared core module
// (../teseo relative to this repo) so Tesea and Teseo share
// one copy. This alias shim keeps existing drives.* call sites
// unchanged; new code may import core/drives directly.
// Type aliases preserve identity (methods, interfaces, errors).
package drives

import core "github.com/cpx8906115/Tesee/core/drives"

type (
	AccountStatus   = core.AccountStatus
	CachedPath      = core.CachedPath
	CloudAddResult  = core.CloudAddResult
	Config          = core.Config
	DirectURL       = core.DirectURL
	Entry           = core.Entry
	Error           = core.Error
	FileHash        = core.FileHash
	FileRef         = core.FileRef
	Guangya         = core.Guangya
	GuangyaConfig   = core.GuangyaConfig
	Kind            = core.Kind
	OfflineResult   = core.OfflineResult
	P115            = core.P115
	P115Config      = core.P115Config
	P123            = core.P123
	P123Config      = core.P123Config
	PathCacheStore  = core.PathCacheStore
	Priority        = core.Priority
	RapidInitResult = core.RapidInitResult
	TransferResult  = core.TransferResult
	UploadOptions   = core.UploadOptions
	UploadResult    = core.UploadResult
)

const (
	DefaultP115TargetDir = core.DefaultP115TargetDir
	KindAuth             = core.KindAuth
	KindInvalid          = core.KindInvalid
	KindManual           = core.KindManual
	KindNetwork          = core.KindNetwork
	KindNotConfigured    = core.KindNotConfigured
	KindNotFound         = core.KindNotFound
	KindThrottle         = core.KindThrottle
	KindUnknown          = core.KindUnknown
	PriorityBatch        = core.PriorityBatch
	PriorityPlayback     = core.PriorityPlayback
)

var (
	HashFile         = core.HashFile
	IsRetryable      = core.IsRetryable
	KindOf           = core.KindOf
	NewGuangya       = core.NewGuangya
	NewP115          = core.NewP115
	NewP123          = core.NewP123
	Parse115Link     = core.Parse115Link
	ParseMinInterval = core.ParseMinInterval
	Parse123Link     = core.Parse123Link
	ParseGuangyaLink = core.ParseGuangyaLink
	SHA1Range        = core.SHA1Range
	SignQuery123     = core.SignQuery123
)
