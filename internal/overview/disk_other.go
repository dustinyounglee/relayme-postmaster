//go:build !linux && !darwin

package overview

func Storage(string) *Disk { return nil }
