//go:build !darwin

package rpc

func lastSleep() Sleep { return Sleep{} }
