package fsutil

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestCloneFileCopiesContent(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	want := bytes.Repeat([]byte("dupe"), 4096)
	if err := os.WriteFile(src, want, 0o644); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "dst")
	if _, err := CloneFile(src, dst); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(dst)
	if !bytes.Equal(got, want) {
		t.Fatal("content differs")
	}

	// writes to the clone must not leak into the source
	os.WriteFile(dst, []byte("changed"), 0o644)
	got, _ = os.ReadFile(src)
	if !bytes.Equal(got, want) {
		t.Fatal("source was modified through the clone")
	}
}

func TestCloneFileRefusesToOverwrite(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	dst := filepath.Join(dir, "dst")
	os.WriteFile(src, []byte("a"), 0o644)
	os.WriteFile(dst, []byte("b"), 0o644)
	if _, err := CloneFile(src, dst); err == nil {
		t.Fatal("expected an error when dst exists")
	}
}
