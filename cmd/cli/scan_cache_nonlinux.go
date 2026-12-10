//go:build !linux

package main

import "os"

func (*fileStamp) addIdentity(os.FileInfo) {}
