//go:build !darwin && !linux

package workspace

import "errors"

func cloneFile(src, dst string) error { return errUnsupportedPlatform }
