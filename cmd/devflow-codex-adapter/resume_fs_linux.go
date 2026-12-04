package main

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

const directoryFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
const readFileFlags = unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_CLOEXEC | unix.O_NONBLOCK

func openDirAt(parent int, name string) (int, error) {
	return unix.Openat(parent, name, directoryFlags, 0)
}

func projectDir(name string) (int, error) {
	fd, err := unix.Open(".", directoryFlags, 0)
	if err != nil {
		return -1, err
	}
	for _, part := range strings.Split(name, "/") {
		next, openErr := openDirAt(fd, part)
		unix.Close(fd)
		if openErr != nil {
			return -1, openErr
		}
		fd = next
	}
	return fd, nil
}

func ensureDirAt(parent int, name string) (int, error) {
	if err := unix.Mkdirat(parent, name, 0700); err != nil && !errors.Is(err, unix.EEXIST) {
		return -1, err
	}
	if err := unix.Fsync(parent); err != nil {
		return -1, err
	}
	return openDirAt(parent, name)
}

func readAt(dir int, name string, max int) ([]byte, error) {
	fd, err := unix.Openat(dir, name, readFileFlags, 0)
	if err != nil {
		return nil, err
	}
	return readRegularFD(fd, name, max)
}

func openFreshIPC(ipc string) (int, error) {
	dir, err := unix.Open(ipc, directoryFlags, 0)
	if err != nil {
		return -1, err
	}
	for _, name := range []string{"request.json", "request.tmp", "response.json", "response.tmp"} {
		var info unix.Stat_t
		if err := unix.Fstatat(dir, name, &info, unix.AT_SYMLINK_NOFOLLOW); !errors.Is(err, os.ErrNotExist) {
			unix.Close(dir)
			return -1, fmt.Errorf("%w: stale IPC", errConflict)
		}
	}
	return dir, nil
}

func publishAt(dir int, name string, data []byte, mode uint32, replace bool) error {
	tmp := ".phase3b-" + rand.Text() + ".tmp"
	fd, err := unix.Openat(dir, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, mode)
	if err != nil {
		return err
	}
	defer unix.Unlinkat(dir, tmp, 0)
	file := os.NewFile(uintptr(fd), tmp)
	_, err = file.Write(data)
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	flags := uint(unix.RENAME_NOREPLACE)
	if replace {
		flags = 0
	}
	if err := unix.Renameat2(dir, tmp, dir, name, flags); err != nil {
		return err
	}
	return unix.Fsync(dir)
}
