//go:build windows

package main

import "syscall"

// Windows has no SIGHUP; use edge-lb ctl reload.
const sighup = syscall.Signal(0x1)
