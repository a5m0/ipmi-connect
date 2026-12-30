package web

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// AppData holds what ~/.config does elsewhere, so it must be as unreachable.
func TestMediaRootsLeaveOutHiddenFolders(t *testing.T) {
	root := realTemp(t)
	hidden := filepath.Join(root, "AppData")
	image := filepath.Join(hidden, "Local", "x.img")
	if err := os.MkdirAll(filepath.Dir(image), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(image, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	m := NewMediaRoots(root)
	if _, err := m.Resolve(image); err != nil {
		t.Fatalf("before hiding: %v", err)
	}
	p, err := syscall.UTF16PtrFromString(hidden)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.SetFileAttributes(p, syscall.FILE_ATTRIBUTE_HIDDEN); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{hidden, image} {
		if _, err := m.Resolve(path); err == nil {
			t.Errorf("%s was accepted although it is hidden", path)
		}
	}
	// The application's own media folder is a root of its own, inside AppData.
	m.AddRoot(filepath.Dir(image))
	if _, err := m.Resolve(image); err != nil {
		t.Errorf("inside a root that lies in a hidden folder: %v", err)
	}
}
