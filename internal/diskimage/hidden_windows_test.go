package diskimage

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestCreateFromFolderLeavesOutFilesWindowsHides(t *testing.T) {
	src := t.TempDir()
	for _, name := range []string{"a.txt", "secret.txt"} {
		if err := os.WriteFile(filepath.Join(src, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	p, err := syscall.UTF16PtrFromString(filepath.Join(src, "secret.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.SetFileAttributes(p, syscall.FILE_ATTRIBUTE_HIDDEN); err != nil {
		t.Fatal(err)
	}
	var copied []string
	err = filepath.WalkDir(src, func(path string, e os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		switch skip := skipHidden(src, path, e); {
		case skip == errSkipFile || path == src:
			return nil
		case skip != nil:
			return skip
		}
		copied = append(copied, e.Name())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(copied) != 1 || copied[0] != "a.txt" {
		t.Errorf("copied %v, want only a.txt", copied)
	}
}
