package hidden

import "syscall"

// hasAttribute reports whether path has the hidden attribute. A path that cannot be read counts as
// hidden.
func hasAttribute(path string) bool {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return true
	}
	attrs, err := syscall.GetFileAttributes(p)
	return err != nil || attrs&syscall.FILE_ATTRIBUTE_HIDDEN != 0
}
