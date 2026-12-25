//go:build !darwin

package repo

func readScanDir(abs string) ([]scanDirEntry, error) {
	return readScanDirGeneric(abs)
}
