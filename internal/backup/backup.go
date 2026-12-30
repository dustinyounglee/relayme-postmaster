// Package backup stores an offline data directory in a versioned gzip tar
// followed by a SHA-256 checksum. This detects damage, not malicious changes.
package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

const magic = "RelayMe-Postmaster-backup-v1\n"

func excluded(name string) bool {
	return name == ".lock" || (!strings.Contains(name, "/") && (strings.HasPrefix(name, ".delivery-") || strings.HasPrefix(name, ".submit-") || strings.HasPrefix(name, ".new-")))
}

func validate(dir string) error {
	for _, name := range []string{"postmaster.db", "mail/auth.db"} {
		fi, err := os.Lstat(filepath.Join(dir, name))
		if err != nil {
			return err
		}
		if !fi.Mode().IsRegular() || fi.Size() == 0 {
			return fmt.Errorf("missing database: %s", name)
		}
	}
	return nil
}

func syncDir(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

// Create requires the service's exclusive data lock. Never publish a partial
// archive, overwrite a backup, or recursively include the output itself.
func Create(dir, target string) error {
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	if err = validate(dir); err != nil {
		return err
	}
	target, err = filepath.Abs(target)
	if err != nil {
		return err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(target))
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(dir, parent)
	if err != nil {
		return err
	}
	if filepath.IsLocal(rel) {
		return errors.New("backup must be outside PM_DATA")
	}
	f, err := os.CreateTemp(parent, ".pm-backup-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	hash := sha256.New()
	out := io.MultiWriter(f, hash)
	if _, err = io.WriteString(out, magic); err != nil {
		return err
	}
	gz := gzip.NewWriter(out)
	tw := tar.NewWriter(gz)
	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == dir {
			return nil
		}
		name, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		name = filepath.ToSlash(name)
		if excluded(name) {
			if d.IsDir() {
				return fmt.Errorf("unexpected data directory %q", name)
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() && !d.IsDir() {
			return fmt.Errorf("unsupported entry %s; use real files", name)
		}
		h, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		h.Name = name
		h.Uid = 0
		h.Gid = 0
		h.Uname = ""
		h.Gname = ""
		if err = tw.WriteHeader(h); err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		src, err := os.Open(path)
		if err != nil {
			return err
		}
		defer src.Close()
		_, err = io.CopyN(tw, src, info.Size())
		return err
	})
	if err != nil {
		return err
	}
	if err = tw.Close(); err != nil {
		return err
	}
	if err = gz.Close(); err != nil {
		return err
	}
	if _, err = f.Write(hash.Sum(nil)); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Link(f.Name(), target); err != nil {
		return err
	}
	return syncDir(parent)
}

// Restore only into a new directory. The staging tree is on the destination
// filesystem, and never contains links or device files.
func Restore(archive, dir string) error {
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		return errors.New("restore requires a new PM_DATA directory")
	}
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	n := info.Size() - sha256.Size
	if !info.Mode().IsRegular() || n <= int64(len(magic)) {
		return errors.New("invalid backup")
	}
	sum := sha256.New()
	stream := io.TeeReader(io.NewSectionReader(f, 0, n), sum)
	prefix := make([]byte, len(magic))
	if _, err = io.ReadFull(stream, prefix); err != nil || string(prefix) != magic {
		return errors.New("invalid backup format")
	}
	gz, err := gzip.NewReader(stream)
	if err != nil {
		return err
	}
	defer gz.Close()
	parent := filepath.Dir(dir)
	stage, err := os.MkdirTemp(parent, ".pm-restore-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	if err = extract(tar.NewReader(gz), stage); err != nil {
		return err
	}
	if extra, err := io.Copy(io.Discard, gz); err != nil || extra != 0 {
		return errors.New("damaged archive trailer")
	}
	var want [sha256.Size]byte
	if _, err = f.ReadAt(want[:], n); err != nil || !bytes.Equal(want[:], sum.Sum(nil)) {
		return errors.New("backup checksum mismatch")
	}
	if err = validate(stage); err != nil {
		return err
	}
	if err = syncDir(stage); err != nil {
		return err
	}
	if _, err = os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		return errors.New("restore target already exists")
	}
	if err = os.Rename(stage, dir); err != nil {
		return err
	}
	return syncDir(parent)
}

func extract(r *tar.Reader, stage string) error {
	for {
		h, err := r.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if !fs.ValidPath(h.Name) || h.Name == "." || strings.Contains(h.Name, `\`) || excluded(h.Name) {
			return errors.New("invalid archive path")
		}
		path := filepath.Join(stage, h.Name)
		switch h.Typeflag {
		case tar.TypeDir:
			if err = os.Mkdir(path, 0700); err != nil {
				return err
			}
		case tar.TypeReg:
			f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
			if err != nil {
				return err
			}
			if _, err = io.CopyN(f, r, h.Size); err == nil {
				err = f.Sync()
			}
			if err = errors.Join(err, f.Close()); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported archive entry %q", h.Name)
		}
	}
}
