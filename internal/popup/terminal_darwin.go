package popup

import "syscall"

const (
	termGet = syscall.TIOCGETA
	termSet = syscall.TIOCSETA
)

func flushTTYInput(fd int) error {
	const fread = 1
	flag := int32(fread)
	return ioctl(fd, syscall.TIOCFLUSH, &flag)
}
