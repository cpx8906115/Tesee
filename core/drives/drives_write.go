//go:build !drives_readonly

package drives

// TransferResult is the outcome of a share transfer.
type TransferResult struct {
	OK          bool
	Status      string // ok / exists / failed
	Detail      string
	TargetDir   string
	LandedNames []string
}

// AccountStatus is the login-state probe result.
type AccountStatus struct {
	OK          bool
	Configured  bool
	Message     string
	NeedsLogin  bool
	NeedsManual bool
	UID         string
}
