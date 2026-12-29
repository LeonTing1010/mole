package core

import (
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/LeonTing1010/mole/utils"
	bolt "github.com/sagernet/bbolt"
)

const (
	MasqueSelector = "ip-relay"
	MasqueEndpoint = "connect-ip"
	MasqueRelease  = "1.15.0-beta.7"
	// SHA-256 of the extracted darwin-arm64 executable, from the verified
	// SagerNet release. Do not execute even "version" before checking it.
	masqueExecutableDigest = "e924829b54828d5e68b45fd57a422875bf87d9a00bf3ba703e8ed12f3ab4dac6"
)

func MasqueEnginePath() string {
	return filepath.Join(utils.BinDir(), "masque-"+MasqueRelease, "sing-box")
}

func MasqueCachePath() string { return filepath.Join(utils.MoleDir(), "masque-"+MasqueRelease+".db") }

func QualifiedMasqueEngine() (string, error) {
	path := MasqueEnginePath()
	st, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !st.Mode().IsRegular() || st.Mode().Perm()&0111 == 0 || st.Mode().Perm()&0022 != 0 {
		return "", fmt.Errorf("invalid MASQUE executable permissions")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err = io.Copy(h, f); err != nil {
		return "", err
	}
	if fmt.Sprintf("%x", h.Sum(nil)) != masqueExecutableDigest {
		return "", fmt.Errorf("unexpected MASQUE engine digest")
	}
	return path, nil
}

func PreflightMasque(configPath string) error {
	engine, err := QualifiedMasqueEngine()
	if err != nil {
		return err
	}
	return checkQualifiedConfig(engine, configPath)
}

// The beta reserves FakeIP ranges transactionally and owns its allocator.
// Only remove selector entries, while the old engine is no longer running.
func resetMasqueSelectors() error {
	path := MasqueCachePath()
	st, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("invalid MASQUE cache")
	}
	if st.Size() == 0 {
		return nil
	}
	db, err := bolt.Open(path, 0600, &bolt.Options{Timeout: 250 * time.Millisecond})
	if err != nil {
		return err
	}
	defer db.Close()
	return deleteSelections(db, []string{ProxySelectorTag, Hy2ProbeSelectorTag, WebSelector, StartupTuneSelector, MasqueSelector})
}
