//go:build !darwin && !linux

package workspace

import "errors"

var errUnsupportedPlatform = errors.New("workspace: reflink unsupported on this platform")
