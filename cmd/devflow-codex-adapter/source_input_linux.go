package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

const sourceInputName = "source-input.json"

type sourceText struct {
	Path    string `json:"path"`
	Digest  string `json:"digest"`
	Size    int    `json:"size"`
	Content string `json:"content"`
}

type sourceIdentity struct {
	Device     uint64 `json:"device"`
	Inode      uint64 `json:"inode"`
	ParentDev  uint64 `json:"parent_device"`
	ParentIno  uint64 `json:"parent_inode"`
	ChangeSec  int64  `json:"change_sec"`
	ChangeNsec int64  `json:"change_nsec"`
}

type sourceInput struct {
	Mode     string         `json:"mode"`
	Binding  binding        `json:"binding"`
	Source   sourceText     `json:"source"`
	Identity sourceIdentity `json:"identity"`
}

func validSourceText(data []byte) bool {
	return len(data) >= 1 && len(data) <= inputLimit && len(data) <= totalInputLimit &&
		utf8.Valid(data) && bytes.IndexByte(data, 0) == -1
}

func privateStat(fd int, mode uint32) (unix.Stat_t, error) {
	var info unix.Stat_t
	if err := unix.Fstat(fd, &info); err != nil {
		return info, err
	}
	if info.Mode != mode || info.Uid != uint32(unix.Geteuid()) || info.Gid != uint32(unix.Getegid()) {
		return info, errors.New("unexpected file owner or mode")
	}
	if err := rejectPOSIXACL(fd, "system.posix_acl_access"); err != nil {
		return info, err
	}
	if mode&unix.S_IFMT == unix.S_IFDIR {
		return info, rejectPOSIXACL(fd, "system.posix_acl_default")
	}
	if info.Nlink != 1 {
		return info, errors.New("unexpected file link count")
	}
	return info, nil
}

func rejectPOSIXACL(fd int, name string) error {
	_, err := unix.Fgetxattr(fd, name, nil)
	if errors.Is(err, unix.ENODATA) || errors.Is(err, unix.ENOTSUP) {
		return nil
	}
	return errors.New("unexpected or unreadable POSIX ACL")
}

func checkPrivateDir(fd int) error {
	_, err := privateStat(fd, unix.S_IFDIR|0700)
	return err
}

func readSourceTarget(target string) (sourceText, sourceIdentity, error) {
	// The caller has already checked the target's lexical path against the
	// trusted configuration and the current WorkPackage.
	parentPath, leaf := path.Split(target)
	parent, err := projectDir(path.Clean(parentPath))
	if err != nil {
		return sourceText{}, sourceIdentity{}, err
	}
	defer unix.Close(parent)
	file, opened, err := openPrivateSourceAt(parent, leaf)
	if err != nil {
		return sourceText{}, sourceIdentity{}, err
	}
	defer file.Close()
	return readSourceTargetAt(parent, target, file, opened)
}

func readSourceTargetAt(parent int, target string, file *os.File, opened unix.Stat_t) (sourceText, sourceIdentity, error) {
	var text sourceText
	var identity sourceIdentity
	parentInfo, err := privateStat(parent, unix.S_IFDIR|0700)
	if err != nil {
		return text, identity, err
	}
	data, err := readPrivateSourceFile(parent, file, opened, inputLimit)
	if err != nil {
		return text, identity, err
	}
	if !validSourceText(data) {
		return text, identity, errors.New("source target must contain bounded nonempty UTF-8 without NUL")
	}

	// Rewalk the name with the original file and directory descriptors held.
	// This catches a detached parent or a renamed leaf with identical bytes.
	parentPath, leaf := path.Split(target)
	currentParent, err := projectDir(path.Clean(parentPath))
	if err != nil {
		return text, identity, err
	}
	defer unix.Close(currentParent)
	currentInfo, err := privateStat(currentParent, unix.S_IFDIR|0700)
	if err != nil {
		return text, identity, err
	}
	if currentInfo.Dev != parentInfo.Dev || currentInfo.Ino != parentInfo.Ino {
		return text, identity, errors.New("source parent changed while reading")
	}
	if err := verifySourceName(currentParent, leaf, opened); err != nil {
		return text, identity, err
	}
	return sourceText{target, digestBytes(data), len(data), string(data)}, sourceIdentity{
		Device: uint64(opened.Dev), Inode: uint64(opened.Ino),
		ParentDev: uint64(parentInfo.Dev), ParentIno: uint64(parentInfo.Ino),
		ChangeSec: int64(opened.Ctim.Sec), ChangeNsec: int64(opened.Ctim.Nsec),
	}, nil
}

func openPrivateSourceAt(dir int, name string) (*os.File, unix.Stat_t, error) {
	var named unix.Stat_t
	if err := unix.Fstatat(dir, name, &named, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return nil, named, err
	}
	if named.Mode&unix.S_IFMT != unix.S_IFREG {
		return nil, named, errors.New("source-edit file is not a regular file")
	}
	fd, err := unix.Openat(dir, name, readFileFlags, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, named, errors.New("source-edit file disappeared before open")
	}
	if err != nil {
		return nil, named, err
	}
	before, err := privateStat(fd, unix.S_IFREG|0600)
	if err != nil {
		unix.Close(fd)
		return nil, before, err
	}
	if !sameFileStat(named, before) {
		unix.Close(fd)
		return nil, before, errors.New("source-edit file changed before reading")
	}
	return os.NewFile(uintptr(fd), name), before, nil
}

func verifySourceName(dir int, name string, expected unix.Stat_t) error {
	var named unix.Stat_t
	if err := unix.Fstatat(dir, name, &named, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if !sameFileStat(expected, named) {
		return errors.New("source-edit file name or identity changed")
	}
	return nil
}

func readPrivateSourceFile(dir int, file *os.File, before unix.Stat_t, max int) ([]byte, error) {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	raw, after, err := readRegularFile(file, max)
	if err != nil {
		return nil, err
	}
	if !sameFileStat(before, after) {
		return nil, errors.New("source-edit file changed while reading")
	}
	return raw, verifySourceName(dir, file.Name(), after)
}

func readPrivateSourceAt(dir int, name string, max int) ([]byte, error) {
	file, before, err := openPrivateSourceAt(dir, name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	raw, err := readPrivateSourceFile(dir, file, before, max)
	if errors.Is(err, os.ErrNotExist) {
		// Only an absent initial directory entry permits first publication.
		return nil, errors.New("source-edit file disappeared while reading")
	}
	return raw, err
}

func readSourceInput(dir int) (sourceInput, bool, error) {
	var snapshot sourceInput
	raw, err := readPrivateSourceAt(dir, sourceInputName, limit)
	if errors.Is(err, os.ErrNotExist) {
		return snapshot, false, nil
	}
	if err != nil {
		return snapshot, false, err
	}
	if decode(raw, &snapshot) != nil || !bytes.Equal(raw, encodeJSON(snapshot)) {
		return snapshot, false, errors.New("invalid source-input.json")
	}
	return snapshot, true, nil
}

func verifyOriginal(snapshot sourceInput) error {
	text, identity, err := readSourceTarget(snapshot.Source.Path)
	if err != nil {
		return err
	}
	if text != snapshot.Source || identity != snapshot.Identity {
		return errors.New("original source content or file identity changed")
	}
	return nil
}
