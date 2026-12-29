package utils

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// The manual ceiling pin. Writing it makes the supervisor's bandwidth scheduler
// stop following the clock and hold the pinned rung; clearing it hands control
// back. The value is the Brutal DOWN ceiling in Mbps, which is also what names
// the selector member the scheduler switches to (core.BandwidthRungTag).
//
// The ceiling file remains a bare integer so an older running daemon still
// honors the pin when startup tuning is enabled for its replacement.

type CeilingSetting struct {
	Down int
	Tune bool
}

// ReadCeiling returns the fixed rung or the starting rung for a startup tune.
func ReadCeiling() int { return readPositiveCeiling(CeilingPath()) }

func ReadCeilingSetting() CeilingSetting {
	down := ReadCeiling()
	return CeilingSetting{Down: down, Tune: down > 0 && readPositiveCeiling(ceilingTunePath()) == down}
}

func ceilingTunePath() string { return filepath.Join(MoleDir(), "ceiling-tune") }

// Keep the next-start choice separate from the live supervisor's ceiling.
func startupRatePath() string { return filepath.Join(MoleDir(), "ceiling-start") }

func ReadStartupRate() int { return readPositiveCeiling(startupRatePath()) }

func WriteStartupRate(down int) error {
	if down <= 0 {
		return fmt.Errorf("startup rate must be positive")
	}
	return writePreferenceFile(startupRatePath(), []byte(strconv.Itoa(down)+"\n"))
}

func readPositiveCeiling(path string) int {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// WriteCeiling pins the ceiling to down Mbps and disables startup tuning.
func WriteCeiling(down int) error {
	return WriteCeilingSetting(CeilingSetting{Down: down})
}

func WriteCeilingSetting(setting CeilingSetting) error {
	if setting.Down <= 0 {
		return fmt.Errorf("ceiling must be positive, got %d", setting.Down)
	}
	if err := removePreferenceFile(startupRatePath()); err != nil {
		return err
	}
	if !setting.Tune {
		if err := removePreferenceFile(ceilingTunePath()); err != nil {
			return err
		}
	}
	data := []byte(strconv.Itoa(setting.Down) + "\n")
	if err := writePreferenceFile(CeilingPath(), data); err != nil {
		return err
	}
	if setting.Tune {
		return writePreferenceFile(ceilingTunePath(), data)
	}
	return nil
}

// The result is separate from the user's setting so the daemon cannot
// overwrite a manual override that arrives during a benchmark.
type tunedCeiling struct {
	Server string
	Seed   int
	Down   int
}

func ReadTunedCeiling(server string, seed int) int {
	data, err := os.ReadFile(filepath.Join(MoleDir(), "tuned-ceiling.json"))
	var last tunedCeiling
	if err != nil || json.Unmarshal(data, &last) != nil || last.Server != server || last.Seed != seed {
		return 0
	}
	return last.Down
}

func WriteTunedCeiling(server string, seed, down int) error {
	data, err := json.Marshal(tunedCeiling{Server: server, Seed: seed, Down: down})
	if err != nil {
		return err
	}
	return writePreferenceFile(filepath.Join(MoleDir(), "tuned-ceiling.json"), data)
}

type tunedRealityRate struct {
	Node       string
	Network    string
	Seed       int
	Down       int
	PHY        int
	NeedsCheck bool `json:",omitempty"`
}

func ReadTunedRealityRate(node, network string, seed int) int {
	return readRealityRate(node, network, seed).Down
}

// Only a measured rate can skip a comparison. A provisional cut can still
// seed preflight so restarting does not reinstate an overloaded rate.
func ReadTunedRealityLink(node, network string, seed int) (int, int) {
	result := readRealityRate(node, network, seed)
	if result.NeedsCheck {
		return 0, 0
	}
	return result.Down, result.PHY
}

func readRealityRate(node, network string, seed int) tunedRealityRate {
	if network == "" {
		return tunedRealityRate{}
	}
	data, err := os.ReadFile(filepath.Join(MoleDir(), "tuned-reality-rate.json"))
	var result tunedRealityRate
	if err != nil || json.Unmarshal(data, &result) != nil ||
		result.Node != node || result.Network != network || result.Seed != seed {
		return tunedRealityRate{}
	}
	return result
}

func WriteTunedRealityRate(node, network string, seed, down int) error {
	return WriteTunedRealityLink(node, network, seed, down, 0)
}

func WriteTunedRealityLink(node, network string, seed, down, phy int) error {
	return SaveRealityRate(node, network, seed, down, phy, false)
}

func SaveRealityRate(node, network string, seed, down, phy int, needsCheck bool) error {
	if network == "" {
		return nil
	}
	data, err := json.Marshal(tunedRealityRate{node, network, seed, down, phy, needsCheck})
	if err != nil {
		return err
	}
	return writePreferenceFile(filepath.Join(MoleDir(), "tuned-reality-rate.json"), data)
}

func writePreferenceFile(path string, data []byte) error {
	file, err := os.CreateTemp(MoleDir(), ".ceiling-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(data)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	ChownToMoleDirOwner(file.Name())
	return os.Rename(file.Name(), path)
}

// ClearCeiling removes the pin, returning the scheduler to clock control.
// A missing file is success — clearing an unpinned ceiling is a no-op.
func ClearCeiling() error {
	if err := removePreferenceFile(startupRatePath()); err != nil {
		return err
	}
	if err := removePreferenceFile(ceilingTunePath()); err != nil {
		return err
	}
	return removePreferenceFile(CeilingPath())
}

func removePreferenceFile(path string) error {
	err := os.Remove(path)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}
