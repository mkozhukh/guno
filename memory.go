package guno

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// processGroupRSS returns the total resident set size (RSS), in bytes, of every
// process in the given process group, by reading /proc. This is Linux-only.
//
// LibreOffice's real memory lives in "soffice.bin", which is a child of the
// "soffice" launcher we start, so we must sum the whole group rather than look
// at the launcher PID alone.
func processGroupRSS(pgid int) (uint64, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0, fmt.Errorf("guno: read /proc (memory usage is Linux-only): %w", err)
	}

	pageSize := uint64(os.Getpagesize())
	var total uint64
	var counted int

	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue // not a "/proc/<pid>" directory
		}

		stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			continue // process may have exited between ReadDir and now
		}
		if procPGID(stat) != pgid {
			continue
		}

		rss, err := readStatmRSS(pid, pageSize)
		if err != nil {
			continue
		}
		total += rss
		counted++
	}

	if counted == 0 {
		return 0, fmt.Errorf("guno: no processes found in group %d", pgid)
	}
	return total, nil
}

// procPGID parses the process group id (the "pgrp" field) from the contents of
// /proc/<pid>/stat. The "comm" field can contain spaces and parentheses, so we
// parse the fields after the last ')'.
func procPGID(stat []byte) int {
	s := string(stat)
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return -1
	}
	// After "...) ": state ppid pgrp ...
	fields := strings.Fields(s[i+1:])
	if len(fields) < 3 {
		return -1
	}
	pgrp, err := strconv.Atoi(fields[2])
	if err != nil {
		return -1
	}
	return pgrp
}

// readStatmRSS returns the RSS in bytes for a single pid from /proc/<pid>/statm.
// The second field is the resident set size in pages.
func readStatmRSS(pid int, pageSize uint64) (uint64, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/statm", pid))
	if err != nil {
		return 0, err
	}
	fields := strings.Fields(string(data))
	if len(fields) < 2 {
		return 0, fmt.Errorf("unexpected /proc/%d/statm format", pid)
	}
	residentPages, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil {
		return 0, err
	}
	return residentPages * pageSize, nil
}
