//go:build unix

package usage

import "syscall"

// oNoFollow refuses to append through a symlink planted in the usage directory.
// Only Unix platforms define it; see nofollow_other.go for the fallback.
const oNoFollow = syscall.O_NOFOLLOW
