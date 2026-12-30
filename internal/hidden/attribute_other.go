//go:build !windows

package hidden

// hasAttribute is for Windows; elsewhere only the name hides a file.
func hasAttribute(string) bool { return false }
