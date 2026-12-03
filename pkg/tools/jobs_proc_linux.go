//go:build linux

package tools

import (
	"fmt"
	"os"
	"strings"
)

// procStat returns the fields of /proc/<pid>/stat after the comm field, so
// index 0 is field 3 (state). comm may contain spaces and parentheses, hence
// the split after the last ')'.
func procStat(pid int) ([]string, error) {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return nil, err
	}
	s := string(raw)
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return nil, fmt.Errorf("malformed /proc/%d/stat", pid)
	}
	return strings.Fields(s[i+1:]), nil
}

// procStart is the kernel start time of pid (field 22 of /proc/<pid>/stat).
func procStart(pid int) (string, error) {
	f, err := procStat(pid)
	if err != nil {
		return "", err
	}
	if len(f) < 20 {
		return "", fmt.Errorf("short /proc/%d/stat", pid)
	}
	return f[19], nil
}

// procZombie reports whether pid is a zombie (state Z or X).
func procZombie(pid int) bool {
	f, err := procStat(pid)
	if err != nil || len(f) == 0 {
		return false
	}
	return f[0] == "Z" || f[0] == "X"
}

func bootID() (string, error) {
	raw, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(raw)), nil
}
