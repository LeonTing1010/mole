package cmd

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/LeonTing1010/mole/utils"
	"github.com/spf13/cobra"
)

func init() {
	serverCmd.AddCommand(&cobra.Command{
		Use:   "looking-glass",
		Short: "Compare direct routes to Vultr Tokyo and Seoul",
		Args:  cobra.NoArgs,
		RunE:  runLookingGlass,
	})
}

func runLookingGlass(cmd *cobra.Command, _ []string) (err error) {
	iface, err := utils.DefaultPhysicalInterface()
	if err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(utils.MoleDir(), "looking-glass.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("acquiring Looking Glass lock: %w", err)
	}

	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Provider test addresses are explicit because the live TUN's DNS can return fake IPs.
	targets := []struct {
		city string
		ip   netip.Addr
	}{
		{"Tokyo", netip.MustParseAddr("108.61.201.151")},
		{"Seoul", netip.MustParseAddr("141.164.34.61")},
	}
	if utils.KillSwitchLoaded() && os.Geteuid() != 0 {
		auth := exec.CommandContext(ctx, "/usr/bin/sudo", "-v")
		auth.Stdin, auth.Stdout, auth.Stderr = cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr()
		if err := auth.Run(); err != nil {
			return fmt.Errorf("authorizing temporary Looking Glass access: %w", err)
		}
	}
	for _, target := range targets {
		release, allowErr := utils.AllowDirectProbeIP(target.ip)
		if allowErr != nil {
			return allowErr
		}
		defer func() { err = errors.Join(err, release()) }()
	}

	fmt.Fprintf(cmd.OutOrStdout(), "Direct via %s · 40 ICMP probes per city\n", iface.Name)
	probeCtx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	type result struct {
		output []byte
		err    error
	}
	var results [2][2]result
	var wg sync.WaitGroup
	for i, target := range targets {
		ip := target.ip.String()
		wg.Go(func() {
			out, err := exec.CommandContext(probeCtx, "/sbin/ping", "-n", "-b", iface.Name,
				"-c", "40", "-i", "0.5", "-W", "1500", "-t", "25", ip).CombinedOutput()
			results[i][0] = result{out, err}
		})
		wg.Go(func() {
			out, err := exec.CommandContext(probeCtx, "/usr/sbin/traceroute", "-n", "-I", "-i", iface.Name,
				"-m", "22", "-q", "1", "-w", "1", ip).CombinedOutput()
			results[i][1] = result{out, err}
		})
	}
	wg.Wait()
	for i, target := range targets {
		fmt.Fprintf(cmd.OutOrStdout(), "\n%s (%s)\n", target.city, target.ip)
		for j, label := range []string{"Ping", "ICMP traceroute"} {
			r := results[i][j]
			fmt.Fprintf(cmd.OutOrStdout(), "%s\n%s", label, r.output)
			if r.err != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "%s %s: %v\n", target.city, label, r.err)
			}
		}
	}
	if err := probeCtx.Err(); err != nil {
		return err
	}
	return errors.Join(results[0][0].err, results[0][1].err, results[1][0].err, results[1][1].err)
}
