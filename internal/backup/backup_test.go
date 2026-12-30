package backup

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestRestoreIntegrity(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "source")
	archive := filepath.Join(dir, "mail.pmb")
	target := filepath.Join(dir, "target")
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(os.MkdirAll(filepath.Join(src, "mail"), 0700))
	for _, f := range []string{"postmaster.db", "mail/auth.db", "admin.token", ".lock", ".submit-123"} {
		check(os.WriteFile(filepath.Join(src, f), []byte(f), 0600))
	}
	if Create(src, filepath.Join(src, "bad.pmb")) == nil {
		t.Fatal("recursive backup allowed")
	}
	check(Create(src, archive))
	if Create(src, archive) == nil {
		t.Fatal("overwrote existing archive")
	}
	check(Restore(archive, target))
	if Restore(archive, target) == nil {
		t.Fatal("overwrote existing data")
	}
	for _, f := range []string{"postmaster.db", "mail/auth.db", "admin.token"} {
		b, err := os.ReadFile(filepath.Join(target, f))
		check(err)
		if string(b) != f {
			t.Fatal(f)
		}
	}
	for _, f := range []string{".lock", ".submit-123"} {
		if _, err := os.Stat(filepath.Join(target, f)); !os.IsNotExist(err) {
			t.Fatal(f)
		}
	}
	b, err := os.ReadFile(archive)
	check(err)
	b[len(b)-1] ^= 1
	check(os.WriteFile(archive, b, 0600))
	if Restore(archive, target+"2") == nil {
		t.Fatal("accepted corrupted backup")
	}
	if _, err = os.Stat(target + "2"); !os.IsNotExist(err) {
		t.Fatal("partial restore exposed")
	}
	check(os.Symlink("postmaster.db", filepath.Join(src, "link")))
	if Create(src, archive+"2") == nil {
		t.Fatal("symlink accepted")
	}
}

func TestUnsafeArchiveEntries(t *testing.T) {
	for _, header := range []tar.Header{{Name: "../file"}, {Name: "/file"}, {Name: "link", Typeflag: tar.TypeSymlink, Linkname: "elsewhere"}, {Name: ".lock"}} {
		var b bytes.Buffer
		tw := tar.NewWriter(&b)
		if err := tw.WriteHeader(&header); err != nil {
			t.Fatal(err)
		}
		tw.Close()
		if err := extract(tar.NewReader(&b), t.TempDir()); err == nil {
			t.Fatal(header.Name)
		}
	}
}
