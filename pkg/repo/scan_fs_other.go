//go:build !darwin

package repo

func readScanDir(abs string) ([]scanDirEntry, error) {
	return readScanDirArena(abs, nil)
}

func readScanDirArena(abs string, arena *scanArena) ([]scanDirEntry, error) {
	return readScanDirGeneric(abs)
}
