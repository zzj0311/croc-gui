package main

import (
	"os"
	"slices"
	"strings"
)

func volumePaths() []string {
	data, _ := os.ReadFile("/proc/self/mountinfo")
	paths := []string{"/"}
	unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	for _, line := range strings.Split(string(data), "\n") {
		left, right, ok := strings.Cut(line, " - ")
		if !ok {
			continue
		}
		mount, filesystem := strings.Fields(left), strings.Fields(right)
		if len(mount) < 6 || len(filesystem) < 3 {
			continue
		}
		path := unescape.Replace(mount[4])
		kind, source, options := filesystem[0], filesystem[1], filesystem[2]
		if strings.HasPrefix(source, "/dev/") ||
			slices.Contains([]string{"zfs", "btrfs", "bcachefs", "overlay"}, kind) ||
			kind == "9p" && strings.Contains(options, ",aname=drvfs;") ||
			(kind == "tmpfs" || kind == "ramfs") && !systemMount(path) {
			paths = append(paths, path)
		}
	}
	return paths
}

func systemMount(path string) bool {
	for _, root := range []string{"/dev", "/proc", "/run", "/sys"} {
		if path == root || strings.HasPrefix(path, root+"/") {
			return true
		}
	}
	return false
}
