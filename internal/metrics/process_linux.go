//go:build linux

package metrics

import (
	"os"
	"syscall"
)

// OpenFDs counts this process's open file descriptors.
func OpenFDs() float64 {
	d, err := os.Open("/proc/self/fd")
	if err != nil {
		return -1
	}
	defer d.Close()
	names, err := d.Readdirnames(-1)
	if err != nil {
		return -1
	}
	return float64(len(names) - 1) // minus the one used to read the directory
}

// MaxFDs returns the soft RLIMIT_NOFILE.
func MaxFDs() float64 {
	var r syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &r); err != nil {
		return -1
	}
	return float64(r.Cur)
}

// SetMaxFDs sets the soft and hard RLIMIT_NOFILE (lowering it needs no privilege).
func SetMaxFDs(n uint64) error {
	r := syscall.Rlimit{Cur: n, Max: n}
	return syscall.Setrlimit(syscall.RLIMIT_NOFILE, &r)
}

// ResidentBytes reads RSS from /proc/self/statm.
func ResidentBytes() float64 {
	b, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return -1
	}
	var size, rss int64
	for i, n := 0, 0; i < len(b); i++ {
		c := b[i]
		if c == ' ' {
			n++
			if n == 2 {
				break
			}
			continue
		}
		if c < '0' || c > '9' {
			break
		}
		if n == 0 {
			size = size*10 + int64(c-'0')
		} else {
			rss = rss*10 + int64(c-'0')
		}
	}
	return float64(rss * int64(os.Getpagesize()))
}
