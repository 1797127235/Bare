//go:build !unix

package runtime

import "os"

// On platforms without flock the session lock is advisory only; Bare's
// supported runtime is Linux, where the real lock is used.
func flockExclusive(*os.File) error { return nil }
func flockUnlock(*os.File) error    { return nil }
