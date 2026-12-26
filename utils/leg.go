package utils

import (
	"fmt"
	"os"
	"strings"
)

const (
	LegAuto     = ""
	LegHy2      = "hy2"
	LegReality  = "reality"
	LegAdaptive = "adaptive"
)

// InitialLeg preserves the legacy pin for a running pre-adaptive daemon. Bind the
// opt-in to that pin so an older CLI changing it also cancels the override.
func InitialLeg() string {
	b, _ := os.ReadFile(LegPath())
	switch v := strings.ToLower(strings.TrimSpace(string(b))); v {
	case LegHy2, LegReality:
		return v
	default:
		return LegAuto
	}
}

func ReadLegMode() string {
	pin := InitialLeg()
	if b, err := os.ReadFile(LegPath() + "-adaptive"); err == nil && string(b) == LegAdaptive+"/"+pin+"\n" {
		return LegAdaptive
	}
	return pin
}

// Health-based failover remains armed under both automatic policies.
func ReadLeg() string {
	if v := ReadLegMode(); v != LegAdaptive {
		return v
	}
	return LegAuto
}

func WriteLeg(leg string) error {
	switch leg {
	case LegAdaptive:
		return writePreferenceFile(LegPath()+"-adaptive", []byte(LegAdaptive+"/"+InitialLeg()+"\n"))
	case LegHy2, LegReality:
		if err := removePreferenceFile(LegPath() + "-adaptive"); err != nil {
			return err
		}
		return writePreferenceFile(LegPath(), []byte(leg+"\n"))
	default:
		return fmt.Errorf("unknown leg %q", leg)
	}
}

func ClearLeg() error {
	if err := removePreferenceFile(LegPath() + "-adaptive"); err != nil {
		return err
	}
	return removePreferenceFile(LegPath())
}
