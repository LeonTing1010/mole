package cmd

import (
	"bytes"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/LeonTing1010/mole/config"
	"github.com/LeonTing1010/mole/core"
	"github.com/LeonTing1010/mole/utils"
)

type masqueProfile struct {
	DeployID    string                   `json:"deploy_id"`
	InstanceID  string                   `json:"instance_id"`
	IPv6        string                   `json:"ipv6"`
	Credentials config.MasqueCredentials `json:"credentials"`
	dir         string
}

var validMasqueID = regexp.MustCompile("^[a-f0-9]{32}$")
var validMasquePassword = regexp.MustCompile("^[-a-zA-Z0-9_]{43}$")

func masqueDir(s Server) (string, error) {
	if !validMasqueID.MatchString(s.DeployID) {
		return "", errors.New("invalid CONNECT-IP deployment")
	}
	return filepath.Join(utils.MoleDir(), "deployments", s.DeployID), nil
}

func newMasqueProfile(s Server, c config.MasqueCredentials) (*masqueProfile, error) {
	dir, err := masqueDir(s)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(filepath.Join(dir, "receipt.json"))
	var rec deploymentRecord
	if err != nil || json.Unmarshal(b, &rec) != nil || rec.Stage != "ready" || rec.ID != s.DeployID || s.InstanceID == "" || s.InstanceID != rec.InstanceID || s.Verification == nil || s.Verification.Status != "ready" {
		return nil, errors.New("CONNECT-IP requires a verified deployment")
	}
	v4, _ := netip.ParseAddr(s.IP)
	v6, _ := netip.ParseAddr(s.IPv6)
	if c.Server != s.IP || !v4.Is4() || !v4.IsGlobalUnicast() || v4.IsPrivate() || !v6.Is6() || v6.Is4In6() || !v6.IsGlobalUnicast() || v6.IsPrivate() || v6.Zone() != "" || !validMasquePassword.MatchString(c.Password) {
		return nil, errors.New("invalid CONNECT-IP node or credentials")
	}
	raw := bytes.TrimSpace([]byte(c.Certificate))
	block, rest := pem.Decode(raw)
	if block == nil || block.Type != "CERTIFICATE" || len(rest) > 0 || !bytes.Equal(raw, bytes.TrimSpace(pem.EncodeToMemory(block))) || len(block.Headers) > 0 {
		return nil, errors.New("invalid CONNECT-IP certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	now := time.Now()
	if err != nil || cert.IsCA || cert.VerifyHostname(config.MasqueServerName) != nil || now.Before(cert.NotBefore) || !now.Before(cert.NotAfter) {
		return nil, errors.New("invalid or expired CONNECT-IP certificate")
	}
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	if _, err = cert.Verify(x509.VerifyOptions{Roots: roots, DNSName: config.MasqueServerName}); err != nil {
		return nil, errors.New("unusable CONNECT-IP certificate")
	}
	return &masqueProfile{DeployID: s.DeployID, InstanceID: s.InstanceID, IPv6: v6.String(), Credentials: c, dir: dir}, nil
}

func readMasqueProfile(s Server) (*masqueProfile, error) {
	dir, err := masqueDir(s)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "masque.json")
	st, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 || st.Size() > 16384 {
		return nil, errors.New("insecure CONNECT-IP registration")
	}
	var saved masqueProfile
	b, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(b, &saved) != nil {
		return nil, errors.New("cannot read CONNECT-IP registration")
	}
	p, err := newMasqueProfile(s, saved.Credentials)
	if err != nil {
		return nil, err
	}
	if saved.DeployID != p.DeployID || saved.InstanceID != p.InstanceID || saved.IPv6 != p.IPv6 {
		return nil, errors.New("CONNECT-IP registration has changed")
	}
	return p, nil
}

func (p *masqueProfile) path() string { return filepath.Join(p.dir, "masque.json") }

func (p *masqueProfile) save() error {
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(p.dir, ".masque-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	// No overwrite, even if another enrollment won the race.
	return os.Link(f.Name(), p.path())
}

func (p *masqueProfile) marker() string { return filepath.Join(p.dir, "masque.enabled") }

// The previous daemon checks the original empty opt-in on every health
// tick. Store next-start policy separately so a change cannot retire
// its live selector. Disabling suspends both modes without losing policy.
func (p *masqueProfile) primaryMarker() string { return filepath.Join(p.dir, "masque.primary") }

func privateMarker(path string) bool {
	st, err := os.Lstat(path)
	return err == nil && st.Mode().IsRegular() && st.Mode().Perm()&0077 == 0 && st.Size() == 0
}

func createMarker(path string) error {
	if privateMarker(path) {
		return nil
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	return f.Close()
}

func (p *masqueProfile) enabled() bool { return p != nil && privateMarker(p.marker()) }
func (p *masqueProfile) enable() error { return createMarker(p.marker()) }

func (p *masqueProfile) mode() string {
	if !p.enabled() {
		return "off"
	}
	if privateMarker(p.primaryMarker()) {
		return "primary"
	}
	return "hybrid"
}

func (p *masqueProfile) setMode(mode string) error {
	if mode != "primary" && mode != "hybrid" {
		return errors.New("unknown CONNECT-IP mode")
	}
	path := p.primaryMarker()
	previous := privateMarker(path)
	if previous == (mode == "primary") {
		return p.enable()
	}
	var err error
	if previous {
		err = os.Remove(path)
	} else {
		err = createMarker(path)
	}
	if err != nil {
		return err
	}
	if err = p.enable(); err != nil {
		if previous {
			return errors.Join(err, createMarker(path))
		}
		return errors.Join(err, os.Remove(path))
	}
	return nil
}

func (p *masqueProfile) disable() error {
	err := os.Remove(p.marker())
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

func (p *masqueProfile) plan() *core.MasquePlan {
	if p == nil {
		return nil
	}
	return &core.MasquePlan{IPv4: netip.MustParseAddr(p.Credentials.Server), IPv6: netip.MustParseAddr(p.IPv6), Enabled: p.enabled}
}

func masquePreference(s Server) string {
	dir, err := masqueDir(s)
	if err != nil {
		return "off"
	}
	return (&masqueProfile{dir: dir}).mode()
}

// The gateway uses a literal IPv4 address. Neither a HY2 handshake nor
// a working TCP fallback is needed to try the verified H3 endpoint.
func primaryStartup(s Server) (startupPaths, error) {
	if ip, err := netip.ParseAddr(s.IP); err != nil || !ip.Is4() {
		return startupPaths{}, errors.New("missing CONNECT-IP node IPv4")
	}
	ends, err := s.endpoints("reality")
	if err != nil {
		return startupPaths{}, err
	}
	p := startupPaths{masquePrimary: true, reality: ends[0]}
	p.loadMasque(s)
	return p, nil
}

func (p *startupPaths) loadMasque(s Server) {
	if p.reality.uri == "" || utils.ReadLegMode() != utils.LegAdaptive {
		return
	}
	if !p.masquePrimary && (p.hy2.uri == "" || len(s.Schedule().Rungs()) < 2 || masquePreference(s) != "hybrid") {
		return
	}
	candidate, err := readMasqueProfile(s)
	if err == nil {
		_, err = core.QualifiedMasqueEngine()
	}
	if err != nil {
		fmt.Println("CONNECT-IP registration or engine unavailable. Keeping the standard engine.")
		return
	}
	p.masque = candidate
}

// The alternate engine's measurement and split must never be published
// against the stable engine. An operator-selected rate applies to either.
func (p startupPaths) standardRecovery(srv Server, path string) (startupPaths, error) {
	p.masque = nil
	if prev := p.launch; prev != nil {
		p.launch = &core.Launch{Source: "standard-recovery", Began: prev.Began, Limit: prev.Limit, Down: srv.Schedule().SafeStart(prev.Limit), HY2: prev.HY2}
		if prev.RequestedDown > 0 {
			p.launch.Down, p.launch.RequestedDown = prev.RequestedDown, prev.RequestedDown
		}
	}
	return p, saveStartupConfig(p, path, core.PreflightEngine, srv.IP, srv.IPv6)
}

func (p startupPaths) masquePlan(srv Server, path, network string) *core.MasquePlan {
	plan := p.masque.plan()
	if plan != nil {
		plan.Recovery = func() (*core.Launch, core.ReplanFunc, error) {
			standard, err := p.standardRecovery(srv, path)
			if err != nil {
				return nil, nil, err
			}
			return standard.launch, standard.replanEngine(srv, path, network), nil
		}
	}
	return plan
}
