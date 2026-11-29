//go:build !unix

package usage

// oNoFollow has no equivalent on this platform, so the flag is dropped. The
// usage directory is operator-owned and only Olla appends to it, so refusing to
// follow a planted symlink is defence in depth rather than the only guard; the
// append stays append-only either way.
const oNoFollow = 0
