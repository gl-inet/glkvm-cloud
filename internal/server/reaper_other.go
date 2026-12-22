//go:build !linux

package server

// startReaper does nothing: only the Linux container runs rttys as PID 1.
func startReaper() {}
