//go:build !linux

package safefile

func renameNoReplace(tmp, path string) error { return errNoRenameNoReplace }
