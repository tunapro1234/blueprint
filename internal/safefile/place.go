package safefile

import (
	"errors"
	"os"
	"syscall"
)

// PlaceNew puts the complete file tmp at path unless path already exists,
// in which case the error wraps os.ErrExist and tmp is left as it was. It
// hard-links tmp to path, so tmp stays until the caller removes it. Where
// hard links are refused (an Android app: SELinux denies link() to
// untrusted_app) it renames tmp to path with RENAME_NOREPLACE instead, which
// is just as atomic and never replaces, but moves tmp away.
func PlaceNew(tmp, path string) error {
	err := linkFile(tmp, path)
	if err == nil || errors.Is(err, os.ErrExist) || !linkRefused(err) {
		return err
	}
	if rerr := renameNoReplace(tmp, path); rerr != nil {
		if errors.Is(rerr, syscall.ENOSYS) || errors.Is(rerr, syscall.EINVAL) || errors.Is(rerr, errNoRenameNoReplace) {
			return err
		}
		return &os.LinkError{Op: "rename", Old: tmp, New: path, Err: rerr}
	}
	return nil
}

// linkFile is os.Link; a test replaces it to act as Android.
var linkFile = os.Link

var errNoRenameNoReplace = errors.New("rename without replace is not available here")

func linkRefused(err error) bool {
	return errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.EOPNOTSUPP)
}
