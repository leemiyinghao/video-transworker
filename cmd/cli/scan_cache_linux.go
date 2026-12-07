package main

import (
	"os"
	"syscall"
)

func (s *fileStamp) addIdentity(info os.FileInfo) {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		s.Device = uint64(stat.Dev)
		s.Inode = uint64(stat.Ino)
		s.ChangeTime = stat.Ctim.Nano()
	}
}
