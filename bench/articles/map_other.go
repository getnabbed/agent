//go:build !unix

package articles

import "os"

// mapFile reads path into memory on platforms without the mmap used on
// unix. The rig is only meant to run for real on Linux and macOS.
func mapFile(path string) ([]byte, func() error, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}

	return data, func() error { return nil }, nil
}
