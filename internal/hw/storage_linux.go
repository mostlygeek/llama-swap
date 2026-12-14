//go:build linux

package hw

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
)

// LocalStorage returns local mounts with current space usage.
func LocalStorage() []StorageMount {
	return localMounts("/proc/self/mountinfo")
}

// Filesystems that live on this machine's own disks. Network shares
// (nfs, cifs, sshfs…) and memory or container layers are left out.
var localFS = map[string]bool{"ext2": true, "ext3": true, "ext4": true, "xfs": true, "btrfs": true, "zfs": true,
	"f2fs": true, "bcachefs": true, "jfs": true, "reiserfs": true, "ntfs": true, "ntfs3": true, "exfat": true, "vfat": true}

// localMounts lists mount points of local filesystems from mountinfo.
func localMounts(mountinfo string) []StorageMount {
	f, err := os.Open(mountinfo)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []StorageMount
	seen := map[string]int{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		// id parent major:minor root mountpoint options ... - fstype source superoptions
		pre, post, ok := strings.Cut(sc.Text(), " - ")
		a, b := strings.Fields(pre), strings.Fields(post)
		if !ok || len(a) < 6 || len(b) < 2 {
			continue
		}
		p := unescapeMount(a[4])
		if p == "/boot" || strings.HasPrefix(p, "/boot/") {
			continue
		}

		mt := StorageMount{Path: p, FSType: b[0], Device: unescapeMount(b[1]), ReadOnly: strings.Contains(","+a[5]+",", ",ro,")}

		if i, ok := seen[p]; ok {
			out[i] = mt
		} else {
			seen[p] = len(out)
			out = append(out, mt)
		}
	}
	visible := out[:0]
	for _, mt := range out {
		if !localFS[mt.FSType] {
			continue
		}
		mt.Kind = diskKind(sysBlock, mt.Device)
		if free, total, err := DiskSpace(mt.Path); err == nil {
			mt.FreeBytes, mt.TotalBytes = uint64(free), uint64(total)
		}
		visible = append(visible, mt)
	}
	return visible
}

const sysBlock = "/sys/class/block"

// diskKind reads queue/rotational of the device, or of its parent disk for a
// partition.
func diskKind(sys, device string) string {
	name := strings.TrimPrefix(device, "/dev/")
	if name == device || strings.HasPrefix(name, "loop") || strings.Contains(name, "/") {
		return ""
	}
	dev, err := filepath.EvalSymlinks(filepath.Join(sys, name))
	if err != nil {
		return ""
	}
	for _, p := range []string{filepath.Join(dev, "queue/rotational"), filepath.Join(filepath.Dir(dev), "queue/rotational")} {
		if b, err := os.ReadFile(p); err == nil {
			if strings.TrimSpace(string(b)) == "1" {
				return "hdd"
			}
			return "ssd"
		}
	}
	return ""
}

// unescapeMount decodes the octal escapes mountinfo uses for spaces etc.
func unescapeMount(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if v, ok := octal(s[i+1 : i+4]); ok {
				b.WriteByte(v)
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func octal(s string) (byte, bool) {
	var v int
	for _, c := range s {
		if c < '0' || c > '7' {
			return 0, false
		}
		v = v*8 + int(c-'0')
	}
	return byte(v), v < 256
}
