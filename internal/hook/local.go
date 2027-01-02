// Package hook reconciles a single local Herdr invocation.
package hook

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

const wireLimit = 2 << 20

var errEndpoint = errors.New("unsafe, changed or disconnected API endpoint")
var errWire = errors.New("invalid API response")

type endpoint struct {
	path             string
	inode            os.FileInfo
	parent, sequence int
	guard            func() bool
	failed           bool
	malformed        bool
	allocation       allocationLoader
}

func localEndpoint(path string, peer int) (endpoint, error) {
	info, err := securePath(path, os.ModeSocket)
	if err != nil || peer <= 1 {
		return endpoint{}, errEndpoint
	}
	return endpoint{path: path, inode: info, parent: peer}, nil
}

// Ancestors must not permit untrusted replacement (sticky shared roots are OK).
func securePath(path string, kind os.FileMode) (os.FileInfo, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == "/" {
		return nil, errEndpoint
	}
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		info, e := os.Lstat(dir)
		if e != nil || !info.IsDir() || !owned(info, true) || (info.Mode().Perm()&022 != 0 && info.Mode()&os.ModeSticky == 0) {
			return nil, errEndpoint
		}
		if dir == "/" {
			break
		}
	}
	info, e := os.Lstat(path)
	if e != nil || info.Mode().Type() != kind || !owned(info, false) || info.Mode().Perm()&022 != 0 {
		return nil, errEndpoint
	}
	if kind == os.ModeSocket && (info.Mode().Perm() != 0600 || info.Sys().(*syscall.Stat_t).Nlink != 1) {
		return nil, errEndpoint
	}
	return info, nil
}

func owned(info os.FileInfo, allowRoot bool) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && (stat.Uid == uint32(os.Geteuid()) || allowRoot && stat.Uid == 0)
}

func (e *endpoint) check() error {
	info, err := securePath(e.path, os.ModeSocket)
	if e.failed || err != nil || !os.SameFile(info, e.inode) {
		return errEndpoint
	}
	if e.guard != nil && !e.guard() {
		return errors.New("unsafe or busy session lock")
	}
	return nil
}

type sessionLock struct {
	*os.File
	valid func() bool
}

func lock(ctx context.Context, dir, socket string) (*sessionLock, error) {
	refused := errors.New("unsafe or busy session lock")
	info, err := securePath(dir, os.ModeDir)
	if err != nil {
		return nil, refused
	}
	path := filepath.Join(dir, fmt.Sprintf("wsb-%x.lock", sha256.Sum256([]byte(socket))))
	fd, err := syscall.Open(path, syscall.O_CREAT|syscall.O_RDWR|syscall.O_NONBLOCK|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0600)
	if err != nil {
		return nil, refused
	}
	file := os.NewFile(uintptr(fd), path)
	valid := func(file *os.File) bool {
		a, x := file.Stat()
		b, y := securePath(path, 0)
		d, z := securePath(dir, os.ModeDir)
		return x == nil && y == nil && z == nil && os.SameFile(a, b) && os.SameFile(d, info) && a.Mode().Perm() == 0600 && a.Size() == 0 && a.Sys().(*syscall.Stat_t).Nlink == 1
	}
	defer func() {
		if file != nil {
			file.Close()
		}
	}()
	if !valid(file) {
		return nil, refused
	}
	wait, cancel := context.WithTimeout(ctx, 750*time.Millisecond)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for wait.Err() == nil {
		if !valid(file) {
			break
		}
		err = syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			if !valid(file) {
				break
			}
			held := file
			file = nil
			return &sessionLock{held, func() bool { return valid(held) }}, nil
		}
		if err != syscall.EWOULDBLOCK && err != syscall.EINTR {
			break
		}
		select {
		case <-wait.Done():
		case <-ticker.C:
		}
	}
	return nil, refused
}

type rpcError string

func (e rpcError) Error() string { return string(e) }

// connect never retries: a new connection is only the next one-shot RPC.
func (e *endpoint) connect(ctx context.Context, discover bool) (*net.UnixConn, error) {
	if ctx.Err() != nil {
		return nil, errEndpoint
	}
	if err := e.check(); err != nil {
		return nil, err
	}
	deadline, _ := ctx.Deadline()
	d := net.Dialer{Deadline: deadline}
	conn, err := d.DialContext(ctx, "unix", e.path)
	if err != nil {
		return nil, errEndpoint
	}
	raw, err := conn.(*net.UnixConn).SyscallConn()
	if err != nil {
		conn.Close()
		return nil, errEndpoint
	}
	var pid int
	var peerErr error
	if raw.Control(func(fd uintptr) { pid, peerErr = peerPID(int(fd)) }) != nil || peerErr != nil || pid <= 1 ||
		!discover && pid != e.parent || e.check() != nil || ctx.Err() != nil || conn.SetDeadline(deadline) != nil {
		conn.Close()
		return nil, errEndpoint
	}
	if discover {
		e.parent = pid
	}
	return conn.(*net.UnixConn), nil
}

func (e *endpoint) rpc(ctx context.Context, method string, params any, result any) (err error) {
	defer func() {
		if errors.Is(err, errEndpoint) {
			e.failed = true
		}
	}()
	conn, err := e.connect(ctx, false)
	if err != nil {
		return err
	}
	defer conn.Close()
	e.sequence++
	id := fmt.Sprintf("wsb-%d", e.sequence)
	if json.NewEncoder(conn).Encode(struct {
		ID     string `json:"id"`
		Method string `json:"method"`
		Params any    `json:"params"`
	}{id, method, params}) != nil {
		return errEndpoint
	}
	line, err := bufio.NewReaderSize(conn, wireLimit).ReadSlice('\n')
	if err == bufio.ErrBufferFull {
		return errWire
	}
	// EOF before a whole frame is a disconnect; after it is the one-shot protocol.
	if err != nil || e.check() != nil {
		return errEndpoint
	}
	var reply struct {
		ID            string
		Result, Error json.RawMessage
	}
	if decode(line, &reply) != nil || reply.ID != id || (len(reply.Result) == 0) == (len(reply.Error) == 0) {
		return errWire
	}
	if len(reply.Error) > 0 {
		var body struct {
			Code    string
			Message *string
		}
		if json.Unmarshal(reply.Error, &body) != nil || body.Code == "" || body.Message == nil {
			return errWire
		}
		if method == "workspace.report_metadata" && body.Code == "workspace_not_found" || method == "pane.report_metadata" && body.Code == "pane_not_found" ||
			method == "plugin.pane.open" && body.Code == "ui_busy" {
			return rpcError(body.Code)
		}
		return rpcError("API rejected request")
	}
	if json.Unmarshal(reply.Result, result) != nil {
		return errWire
	}
	return nil
}
