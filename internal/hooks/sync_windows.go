//go:build windows

package hooks

// syncDir does nothing on Windows because directory handles do not support fsync.
func syncDir(string) error {
	return nil
}
