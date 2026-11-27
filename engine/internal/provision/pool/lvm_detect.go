/*
2026 © Postgres.ai
*/

package pool

import (
	"os"
	"path/filepath"
	"strings"
)

const (
	// xfs defines the XFS filesystem name.
	xfs = "xfs"

	defaultProcMountsPath  = "/proc/self/mounts"
	fallbackProcMountsPath = "/proc/mounts"
	minProcMountFields     = 3
)

// isLVMDeviceSource reports whether a Linux mount source device path corresponds to a device-mapper
// / LVM logical volume (/dev/mapper/* or /dev/dm-*).
func isLVMDeviceSource(source string) bool {
	trimmed := strings.TrimSpace(source)
	if strings.HasPrefix(trimmed, "/dev/mapper/") && len(trimmed) > len("/dev/mapper/") {
		return true
	}

	if strings.HasPrefix(trimmed, "/dev/dm-") && len(trimmed) > len("/dev/dm-") {
		rest := trimmed[len("/dev/dm-"):]
		for i := 0; i < len(rest); i++ {
			if rest[i] < '0' || rest[i] > '9' {
				return false
			}
		}

		return true
	}

	return false
}

func unescapeMountField(s string) string {
	r := strings.NewReplacer(
		`\040`, " ",
		`\011`, "\t",
		`\012`, "\n",
		`\134`, `\`,
	)

	return r.Replace(s)
}

// findMountSourceForPath resolves the deepest mount entry in a /proc/mounts-formatted table
// covering targetPath.
func findMountSourceForPath(targetPath, mountsContent string) (source, mountPoint, fsType string, ok bool) {
	cleanTarget := filepath.Clean(strings.TrimSpace(targetPath))
	if cleanTarget == "" {
		return "", "", "", false
	}

	bestLen := -1

	for _, line := range strings.Split(mountsContent, "\n") {
		fields := strings.Fields(line)
		if len(fields) < minProcMountFields {
			continue
		}

		src := unescapeMountField(fields[0])
		mp := filepath.Clean(unescapeMountField(fields[1]))
		fst := fields[2]

		if cleanTarget != mp && mp != "/" && !strings.HasPrefix(cleanTarget, mp+"/") {
			continue
		}

		if len(mp) > bestLen {
			bestLen = len(mp)
			source = src
			mountPoint = mp
			fsType = fst
			ok = true
		}
	}

	return source, mountPoint, fsType, ok
}

// isLVMMountFromTable reports whether targetPath is itself the mount point of an LVM volume
// (device-mapper source /dev/mapper/* or /dev/dm-*) in mountsContent. A directory that only
// inherits a device-mapper filesystem from a parent mount, such as an LVM or LUKS root or a
// bind-mounted parent directory, is not an LVM pool. A pool directory that is itself the target of
// a bind mount from a device-mapper filesystem cannot be told from a real LVM volume here and is
// reported as one.
func isLVMMountFromTable(targetPath, mountsContent string) bool {
	source, mountPoint, _, ok := findMountSourceForPath(targetPath, mountsContent)
	if !ok || mountPoint != filepath.Clean(strings.TrimSpace(targetPath)) {
		return false
	}

	if isLVMDeviceSource(source) {
		return true
	}

	if resolved, err := filepath.EvalSymlinks(source); err == nil && isLVMDeviceSource(resolved) {
		return true
	}

	return false
}

// detectFSInfoFromMounts promotes ext4/xfs mounts backed by LVM device-mapper devices to "lvm"
// so pool discovery surfaces ErrLVMRemoved cleanly instead of falling through to ErrNoPools.
func detectFSInfoFromMounts(targetPath, detectedFSType, mountsContent string) string {
	if (detectedFSType == ext4 || detectedFSType == xfs) && isLVMMountFromTable(targetPath, mountsContent) {
		return removedLVMMode
	}

	return detectedFSType
}

func isLVMMountPath(targetPath string) bool {
	data, err := os.ReadFile(defaultProcMountsPath)
	if err != nil {
		data, err = os.ReadFile(fallbackProcMountsPath)
		if err != nil {
			return false
		}
	}

	return isLVMMountFromTable(targetPath, string(data))
}
