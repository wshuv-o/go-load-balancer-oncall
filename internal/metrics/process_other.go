//go:build !linux

package metrics

import "errors"

// OpenFDs is not implemented off Linux.
func OpenFDs() float64 { return -1 }

// MaxFDs is not implemented off Linux.
func MaxFDs() float64 { return -1 }

// SetMaxFDs is not implemented off Linux.
func SetMaxFDs(uint64) error { return errors.New("rlimit: only supported on linux") }

// ResidentBytes is not implemented off Linux.
func ResidentBytes() float64 { return -1 }
