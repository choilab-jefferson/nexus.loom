//go:build !linux

package tools

import (
	"fmt"
	"os/exec"
	"strings"
)

// Best-effort identity on non-Linux Unix systems, as in the job-record spec:
// whitespace-normalised `ps lstart` and kern.boottime epoch seconds.

func procStart(pid int) (string, error) {
	out, err := exec.Command("ps", "-o", "lstart=", "-p", fmt.Sprint(pid)).Output()
	if err != nil {
		return "", err
	}
	s := strings.Join(strings.Fields(string(out)), " ")
	if s == "" {
		return "", fmt.Errorf("no start time for pid %d", pid)
	}
	return s, nil
}

func procZombie(pid int) bool {
	out, err := exec.Command("ps", "-o", "stat=", "-p", fmt.Sprint(pid)).Output()
	return err == nil && strings.HasPrefix(strings.TrimSpace(string(out)), "Z")
}

func bootID() (string, error) {
	out, err := exec.Command("sysctl", "-n", "kern.boottime").Output()
	if err != nil {
		return "", err
	}
	// "{ sec = 1764720000, usec = 0 } Mon ..."
	s := string(out)
	i := strings.Index(s, "sec =")
	if i < 0 {
		return "", fmt.Errorf("unparsable kern.boottime")
	}
	f := strings.FieldsFunc(s[i+len("sec ="):], func(r rune) bool { return r < '0' || r > '9' })
	if len(f) == 0 {
		return "", fmt.Errorf("unparsable kern.boottime")
	}
	return f[0], nil
}
