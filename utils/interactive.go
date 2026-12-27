package utils

import (
	"os"
	"path/filepath"
)

func InteractiveEnabled() bool {
	data, err := os.ReadFile(filepath.Join(MoleDir(), "interactive"))
	return err == nil && string(data) == "on\n"
}

func SetInteractive(on bool) error {
	path := filepath.Join(MoleDir(), "interactive")
	if on {
		return writePreferenceFile(path, []byte("on\n"))
	}
	return removePreferenceFile(path)
}
