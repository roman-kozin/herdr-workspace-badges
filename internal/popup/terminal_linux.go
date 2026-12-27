package popup

import "syscall"

const (
	termGet = syscall.TCGETS
	termSet = 0x5402 // TCSETS, apply immediately without draining output.
)

func flushTTYInput(fd int) error {
	const tcflsh = 0x540b
	for {
		_, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), tcflsh, 0) // TCIFLUSH
		if e == 0 {
			return nil
		}
		if e != syscall.EINTR {
			return e
		}
	}
}
