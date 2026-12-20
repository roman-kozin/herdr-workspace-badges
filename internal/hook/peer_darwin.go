package hook

import "syscall"

func peerPID(fd int) (int, error) {
	const localPeerPID = 2 // SOL_LOCAL / LOCAL_PEERPID
	return syscall.GetsockoptInt(fd, 0, localPeerPID)
}
