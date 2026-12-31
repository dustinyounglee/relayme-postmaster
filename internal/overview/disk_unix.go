//go:build linux || darwin

package overview

import "syscall"

func Storage(dir string) *Disk {
	var stat syscall.Statfs_t
	if syscall.Statfs(dir, &stat) != nil || stat.Bsize <= 0 || stat.Blocks == 0 {
		return nil
	}
	block := uint64(stat.Bsize)
	return &Disk{Available: uint64(stat.Bavail) * block, Total: uint64(stat.Blocks) * block}
}
