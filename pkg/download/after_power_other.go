//go:build !windows

package download

// Added in this fork of Gopeed (25 December 2026).

var powerSupported = false

var powerAction = func(AfterAction) error { return ErrAfterUnsupported }
