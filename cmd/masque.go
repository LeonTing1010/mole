package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"time"

	"github.com/LeonTing1010/mole/config"
	"github.com/LeonTing1010/mole/core"
	"github.com/LeonTing1010/mole/utils"
	"github.com/spf13/cobra"
)

func init() {
	rootCmd.AddCommand(&cobra.Command{
		Use: "masque [status|check|enroll|on|off]", Short: "Verify and enable CONNECT-IP for adaptive routing",
		Long: `enroll reads the new node's client JSON from stdin and verifies it before saving.
check and on use a temporary, unprivileged engine for two fixed HTTPS exits and
two UDP echoes. Only synthetic requests leave the machine. These checks leave TUN and system DNS alone.
Activation requires an adaptive start. off retires the relay without reconnecting.
The next start after off uses the standard engine.`,
		Args: cobra.MaximumNArgs(1), RunE: runMasque,
	})
}

func retireMasque() error {
	st, err := utils.ReadState()
	if err != nil || st.MasqueStatus != "active" || !utils.IsRunning(st.PID) {
		return nil
	}
	return core.NewClashClient("127.0.0.1:9090").FollowPrimary()
}

func runMasque(cmd *cobra.Command, args []string) error {
	action := "status"
	if len(args) > 0 {
		action = args[0]
	}
	s, err := ActiveServer()
	if err != nil {
		return err
	}
	dir, err := masqueDir(*s)
	if err != nil {
		return err
	}
	switch action {
	case "off":
		if err := (&masqueProfile{dir: dir}).disable(); err != nil {
			return err
		}
		if err := retireMasque(); err != nil {
			return err
		}
		fmt.Println("CONNECT-IP off. Standard engine at next normal start.")
		return nil
	case "status":
		p, err := readMasqueProfile(*s)
		if os.IsNotExist(err) {
			fmt.Println("CONNECT-IP unregistered.")
			return nil
		}
		if err != nil {
			return err
		}
		_, err = core.QualifiedMasqueEngine()
		fmt.Printf("CONNECT-IP enabled=%t engine_verified=%t adaptive=%t\n", p.enabled(), err == nil, utils.ReadLegMode() == utils.LegAdaptive)
		if st, e := utils.ReadState(); e == nil && st.Server == s.Name && st.MasqueStatus != "" && utils.IsRunning(st.PID) {
			fmt.Println("Live", st.MasqueStatus)
		} else {
			fmt.Println("Live inactive")
		}
		return err
	case "check", "enroll", "on":
	default:
		return fmt.Errorf("expected status, check, enroll, on or off")
	}
	var p *masqueProfile
	if action == "enroll" {
		var c config.MasqueCredentials
		b, e := io.ReadAll(io.LimitReader(cmd.InOrStdin(), 16385))
		if e != nil || len(b) > 16384 || json.Unmarshal(b, &c) != nil {
			return errors.New("expected private CONNECT-IP enrollment JSON on stdin")
		}
		p, err = newMasqueProfile(*s, c)
	} else {
		p, err = readMasqueProfile(*s)
	}
	if err != nil {
		return err
	}
	proof, err := p.check(cmd.Context())
	if err != nil {
		return err
	}
	fmt.Printf("CONNECT-IP IPv4=%v IPv6=%v UDP4=%v UDP6=%v\n", proof.IPv4.Round(time.Millisecond), proof.IPv6.Round(time.Millisecond), proof.UDP4.Round(time.Millisecond), proof.UDP6.Round(time.Millisecond))
	if !proof.Ready() {
		return errors.New("CONNECT-IP dual-stack verification failed")
	}
	if action == "check" {
		return nil
	}
	current, err := ActiveServer()
	if err != nil || current.InstanceID != p.InstanceID || current.DeployID != p.DeployID || current.IP != p.Credentials.Server || current.IPv6 != s.IPv6 {
		return errors.New("active deployment changed during verification")
	}
	if action == "enroll" {
		if err = p.save(); err != nil {
			return err
		}
	}
	if err = p.enable(); err != nil {
		return err
	}
	fmt.Println("CONNECT-IP verified. Enabled at the next normal adaptive start.")
	return nil
}

func (p *masqueProfile) check(parent context.Context) (core.MasqueProof, error) {
	bin, err := core.QualifiedMasqueEngine()
	if err != nil {
		return core.MasqueProof{}, err
	}
	ifi, err := utils.DefaultPhysicalInterface()
	if err != nil {
		return core.MasqueProof{}, err
	}
	return p.probe(parent, bin, ifi.Name, p.Credentials.Endpoint())
}

func (p *masqueProfile) probe(parent context.Context, bin, iface string, ep config.MasqueEndpointOptions) (core.MasqueProof, error) {
	var zero core.MasqueProof
	dir, err := os.MkdirTemp("", "mole-ip-")
	if err != nil {
		return zero, err
	}
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	proc := &protocolProbe{cancel: cancel, done: make(chan error, 1), dir: dir}
	defer proc.Close()
	targets := core.MasqueTargets()
	var listeners []io.Closer
	defer func() {
		for _, l := range listeners {
			l.Close()
		}
	}()
	for i := range targets {
		if targets[i].Network == "tcp" {
			l, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				return zero, err
			}
			listeners = append(listeners, l)
			targets[i].Port = l.Addr().(*net.TCPAddr).Port
		} else {
			l, err := net.ListenPacket("udp4", "127.0.0.1:0")
			if err != nil {
				return zero, err
			}
			listeners = append(listeners, l)
			targets[i].Port = l.LocalAddr().(*net.UDPAddr).Port
		}
	}
	in, rules := config.MasqueGates(targets)
	rules = append(rules, config.RouteRule{Action: "reject"})
	data, err := json.Marshal(map[string]any{
		"log": map[string]string{"level": "info"}, "inbounds": in, "endpoints": []config.MasqueEndpointOptions{ep},
		"route": map[string]any{"rules": rules, "default_interface": iface},
	})
	if err != nil {
		return zero, err
	}
	if err = proc.start(ctx, bin, data, listeners); err != nil {
		return zero, errors.New("cannot start isolated CONNECT-IP engine")
	}
	result := core.CheckMasque(ctx, *p.plan(), targets)
	return result, ctx.Err()
}
