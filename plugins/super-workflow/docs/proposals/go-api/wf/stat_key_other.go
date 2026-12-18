//go:build !unix

package wf

import "os"

func fillUnixStatKey(_ *fileStatKey, _ os.FileInfo) {}
