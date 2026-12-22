//go:build !linux

package platform

// mountReadOnly reports false off Linux. bootyctl's host commands refuse
// non-Linux hosts in preflight, so detection there only has to compile.
func mountReadOnly(string) bool { return false }
