package darwin

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestCloneSnapshotIsolatesChanges(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "published")
	destination := filepath.Join(dir, "stage")
	original := bytes.Repeat([]byte{7}, 8192)
	if err := os.WriteFile(source, original, 0600); err != nil {
		t.Fatal(err)
	}
	base, err := os.Open(source)
	if err != nil {
		t.Fatal(err)
	}
	defer base.Close()
	cloned, err := cloneSnapshot(base, destination)
	if err != nil {
		t.Fatal(err)
	}
	if !cloned {
		t.Skip("filesystem does not support clones")
	}
	stage, err := os.OpenFile(destination, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer stage.Close()
	changed := bytes.Repeat([]byte{9}, 1024)
	if _, err := stage.WriteAt(changed, 4096); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(source)
	if err != nil || !bytes.Equal(got, original) {
		t.Fatal("writing cloned pages changed the published snapshot", err)
	}
	got, err = os.ReadFile(destination)
	copy(original[4096:], changed)
	if err != nil || !bytes.Equal(got, original) {
		t.Fatal("clone did not preserve the unchanged pages", err)
	}
}
