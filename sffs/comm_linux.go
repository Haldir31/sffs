package main

import (
	"fmt"
	"os"
	"strings"
)

// procComm : nom court du processus pid (comme ps -o comm).
func procComm(pid uint32) (string, error) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

func platformMountOptions() []string { return nil }
