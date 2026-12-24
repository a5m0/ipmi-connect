// Package hidden tells which files the user's system hides, so that they are not offered for or
// copied into disk images.
package hidden

import (
	"path/filepath"
	"strings"
)

// Is reports whether the last component of path is hidden: its name starts with a dot or, on
// Windows, it has the hidden attribute, as AppData does.
func Is(path string) bool {
	return strings.HasPrefix(filepath.Base(path), ".") || hasAttribute(path)
}
