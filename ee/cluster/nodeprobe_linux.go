// Copyright (c) OpenCSG. Licensed under the CSGLite Enterprise Edition License.
// See ee/LICENSE for details.

//go:build linux

package cluster

import (
	"context"
	"path/filepath"

	"golang.org/x/sys/unix"
)

var defaultLinuxRoots = linuxProbeRoots{
	sysRoot:  "/sys",
	procRoot: "/proc",
	devRoot:  "/dev",
}

func probeNetwork(_ context.Context) NetworkCapabilities {
	return probeLinuxNetwork(defaultLinuxRoots, collectInterfaceIPs())
}

func probeOSBaseline(_ context.Context) OSBaselineInfo {
	info := probeLinuxOSBaseline(defaultLinuxRoots)
	var rl unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_MEMLOCK, &rl); err == nil {
		if rl.Cur == unix.RLIM_INFINITY {
			info.MemlockUnlimited = true
		} else {
			info.MemlockLimitBytes = rl.Cur
		}
	}
	var nofileRL unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &nofileRL); err == nil {
		info.NofileLimit = nofileRL.Cur
	}
	var st unix.Statfs_t
	if err := unix.Statfs(filepath.Join(defaultLinuxRoots.devRoot, "shm"), &st); err == nil && st.Bsize > 0 {
		bsize := uint64(st.Bsize)
		info.ShmTotalBytes = st.Blocks * bsize
		info.ShmFreeBytes = st.Bavail * bsize
	}
	var uts unix.Utsname
	if err := unix.Uname(&uts); err == nil {
		info.KernelVersion = unix.ByteSliceToString(uts.Release[:])
	}
	return info
}
