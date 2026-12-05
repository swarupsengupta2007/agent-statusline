//go:build windows

package claude

import "os"

// fileIno is 0 on Windows: FileInfo carries no file index there, so a replaced
// transcript is caught only by the size/offset check.
func fileIno(os.FileInfo) uint64 { return 0 }
