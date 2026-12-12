//go:build !darwin

package darwin

import "os"

func cloneSnapshot(_ *os.File, _ string) (bool, error) {
	return false, nil
}
