package drives

// TransferResult is the outcome of a share transfer.
//
// Status "pending" (all four paths: 115/光鸭 × 整包/选集） means
// the upstream accepted the transfer but landing is not fully
// visible yet. It is never "failed": a failed ledger row may be
// re-claimed and the whole pack re-transferred, while a pending
// row is reconciled against the target dir / archive records
// and only then marked ok (A-round 2026-12-30).
type TransferResult struct {
	OK          bool
	Status      string // ok / exists / pending / failed
	Detail      string
	TargetDir   string
	LandedNames []string
	// ExpectedNames is every root/selected entry name that must
	// be present in TargetDir for the transfer to be complete.
	// The pending reconciler checks exactly this set.
	ExpectedNames []string
	// SelectedCount is the validated selection size for
	// TransferShareSelected (0 for whole-pack transfers).
	SelectedCount int
}

// transferUncertain reports whether a transfer-call error leaves
// the upstream outcome unknown (transport failure, timeout, 5xx:
// the request may have been accepted). Auth/invalid/manual/
// not-configured errors are deterministic refusals — nothing was
// accepted, so they stay hard errors. Uncertain outcomes become
// Status "pending" for the reconciler, never "failed".
func transferUncertain(err error) bool {
	switch KindOf(err) {
	case KindAuth, KindInvalid, KindManual, KindNotConfigured:
		return false
	}
	return err != nil
}

// AccountStatus is the login-state probe result.
type AccountStatus struct {
	OK          bool
	Configured  bool
	Message     string
	NeedsLogin  bool
	NeedsManual bool
	UID         string
	// Space usage when the probe endpoint reports it (光鸭
	// assets); 0 = unknown/not reported (115 has no verified
	// space endpoint in this codebase — never guessed).
	UsedBytes  int64
	TotalBytes int64
}
