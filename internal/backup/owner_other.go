//go:build !unix

package backup

// inheritOwnership is a no-op where file ownership works differently.
func inheritOwnership(from, to string, sameEntry bool) {}
