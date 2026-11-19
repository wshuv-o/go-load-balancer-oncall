//go:build !linux

// Command gameday needs Linux (user and network namespaces, tc netem).
package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "gameday runs on Linux only (it uses unshare -rn and tc netem); on Windows use WSL")
	os.Exit(1)
}
