//go:build linux

package health

import "syscall"

func diskUsage(path string) (DiskInfo, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return DiskInfo{}, err
	}
	info := DiskInfo{
		Total: st.Blocks * uint64(st.Bsize),
		Free:  st.Bavail * uint64(st.Bsize),
	}
	if info.Total > 0 {
		info.UsedPct = float64(info.Total-info.Free) / float64(info.Total) * 100
	}
	// Device id lets the UI collapse paths that share a filesystem.
	var s syscall.Stat_t
	if err := syscall.Stat(path, &s); err == nil {
		info.Device = uint64(s.Dev)
	}
	return info, nil
}
