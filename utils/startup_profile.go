package utils

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// StartupProfile holds only an opaque path digest and completed measurement
// evidence. The current implementation always leaves upload to QUIC. Include
// that policy in the digest so another policy cannot inherit this result.
type StartupProfile struct {
	Key               string
	Measured          time.Time
	Down              int
	Split             bool
	Idle, Loaded, Web time.Duration
	Delivery, Goodput float64
	WebWins           bool
}

func ReadStartupProfile() StartupProfile {
	var p StartupProfile
	data, err := os.ReadFile(filepath.Join(MoleDir(), "startup-path.json"))
	if err != nil || json.Unmarshal(data, &p) != nil {
		return StartupProfile{}
	}
	return p
}

func WriteStartupProfile(p StartupProfile) error {
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return writePreferenceFile(filepath.Join(MoleDir(), "startup-path.json"), b)
}
