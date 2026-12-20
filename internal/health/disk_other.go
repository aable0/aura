//go:build !linux

package health

// diskUsage is a stub for non-linux hosts (the app targets linux/arm64); it
// reports no disk data rather than failing the build.
func diskUsage(path string) (DiskInfo, error) {
	return DiskInfo{}, nil
}
