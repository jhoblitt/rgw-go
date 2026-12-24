package checkcluster

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

// groupPoll is how often a group that is to end is looked at.
const groupPoll = 50 * time.Millisecond

// endWhole has the end of cmd's context end whatever cmd started too: sig
// asks it to stop, and it is killed after grace. cmd.Run returns only once
// none of it is left. What sudo runs as root takes no signal and is waited
// for. cmd gets a session of its own, without a terminal, as a program that
// asked a question from outside the terminal's own group would hang.
func endWhole(cmd *exec.Cmd, sig syscall.Signal, grace time.Duration) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error {
		group := cmd.Process.Pid
		err := syscall.Kill(-group, sig)
		for start := time.Now(); alive(group); time.Sleep(groupPoll) {
			if time.Since(start) >= grace {
				_ = syscall.Kill(-group, syscall.SIGKILL) //nolint:errcheck // alive tells what came of it
			}
		}
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
}

// alive reports whether a process of the group runs. A zombie does not, and
// may stay: in a builder the first process is the go command, which reaps
// none but its own children.
func alive(group int) bool {
	if errors.Is(syscall.Kill(-group, 0), syscall.ESRCH) {
		return false
	}
	stats, err := filepath.Glob("/proc/[0-9]*/stat")
	if err != nil {
		return true
	}
	zombies := false
	for _, p := range stats {
		b, err := os.ReadFile(p) //nolint:gosec // a process's own state
		if err != nil {
			continue // it is gone
		}
		// PID (NAME) STATE PPID PGRP, and NAME may hold any character.
		f := bytes.Fields(b[bytes.LastIndexByte(b, ')')+1:])
		if len(f) < 3 || string(f[2]) != strconv.Itoa(group) {
			continue
		}
		if string(f[0]) != "Z" {
			return true
		}
		zombies = true
	}
	// With neither, one started while the others were looked at.
	return !zombies
}
