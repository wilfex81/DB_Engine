//go:build !(linux || darwin || freebsd || netbsd || openbsd)

package dbengine

import "os"

func lockFile(string) (*os.File, error) { return nil, nil }

func unlockFile(*os.File) {}
