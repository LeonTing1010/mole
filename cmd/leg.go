package cmd

import (
	"fmt"
	"strings"
	"time"

	"github.com/LeonTing1010/mole/core"
	"github.com/LeonTing1010/mole/utils"
	"github.com/spf13/cobra"
)

var legCmd = &cobra.Command{
	Use:   "leg [hy2|reality|auto|adaptive]",
	Short: "Choose automatic failover or pin one transport",
	Long: `Choose how new connections use the two protocols on the same node.

  reality   Hold VLESS+REALITY over TCP/443.
  hy2       Hold the hysteria2 bandwidth ladder over UDP/443.
  adaptive  Keep automatic failover. With ceiling tune, qualify the path
            before startup (up to 16 MiB of bulk data on a cold path).
            Otherwise, compare healthy legs while idle (up to 8 MiB
            per comparison, hourly and on link or rung changes).
  auto      Use REALITY as primary with measured fallback and recovery.

Existing connections keep their original transport when the mode changes.
A single connection uses one protocol. The two protocols share the same node
and uplink, so their configured ceilings do not add up to guaranteed bandwidth.`,
	Args: cobra.MaximumNArgs(1),
	RunE: runLeg,
}

func init() { rootCmd.AddCommand(legCmd) }

func runLeg(_ *cobra.Command, args []string) error {
	srv, err := ActiveServer()
	if err != nil {
		return err
	}
	if len(args) == 0 {
		printLeg(srv)
		return nil
	}

	// Resolve everything that can fail before writing anything, so a typo or a
	// node without a standby leg leaves both the pin and the live selector
	// exactly as they were.
	arg := strings.ToLower(strings.TrimSpace(args[0]))
	var target, want string
	switch arg {
	case "both":
		return fmt.Errorf("mixed routing has been removed; use \"mole leg auto\", \"mole leg reality\" or \"mole leg hy2\"")
	case "adaptive":
		if masquePreference(*srv) == "primary" {
			if _, err := srv.endpoints("reality"); err != nil {
				return fmt.Errorf("CONNECT-IP primary requires a REALITY fallback")
			}
		} else if srv.StandbyURI() == "" || len(srv.Schedule().Rungs()) < 2 {
			return fmt.Errorf("adaptive mode requires REALITY and a Hysteria2 bandwidth ladder")
		}
		want = utils.LegAdaptive
	case "auto":
		want = utils.LegAuto
	case "reality", "tcp":
		if srv.StandbyURI() == "" {
			return fmt.Errorf("server %q has no REALITY leg — it was deployed before both legs became standard; redeploy with \"mole server deploy\" to get one", srv.Name)
		}
		want, target = utils.LegReality, core.RealityLegTag
	case "hy2", "hysteria2", "udp":
		want = utils.LegHy2
		target = core.BandwidthRungTag(currentRung(srv))
	default:
		return fmt.Errorf("expected \"hy2\", \"reality\", \"adaptive\" or \"auto\", got %q", args[0])
	}
	pid, perr := utils.ReadPID()
	running := perr == nil && utils.IsRunning(pid)

	// Persist the intent first, for the same reason `mole ceiling` does: if the
	// Clash call below fails because the daemon is down, the pin still applies
	// the moment the supervisor next ticks, and the two can never disagree
	// about what was asked for.
	if want == utils.LegAuto {
		if err := utils.ClearLeg(); err != nil {
			return fmt.Errorf("clear leg pin: %w", err)
		}
	} else if err := utils.WriteLeg(want); err != nil {
		return fmt.Errorf("write leg pin: %w", err)
	}

	if want == utils.LegAdaptive {
		if masquePreference(*srv) == "primary" {
			fmt.Println("CONNECT-IP primary selected for the next normal start.")
			return nil
		}
		fmt.Println("Adaptive selection enabled. Combine with ceiling tune for selection at the next normal start.")
		return nil
	}
	if !running {
		if want == utils.LegAuto {
			fmt.Println("Leg → auto — mole will choose when it starts.")
		} else {
			fmt.Printf("Leg pinned to %s — will apply when mole starts.\n", want)
		}
		return nil
	}
	if err := retireMasque(); err != nil {
		return err
	}
	if liveMasquePrimary() {
		fmt.Println("The current engine uses REALITY. The saved leg policy applies at the next normal start.")
		return nil
	}
	clash := core.NewClashClient("127.0.0.1:9090")

	// Clearing the pin deliberately does NOT select anything. The right leg
	// under "auto" depends on failover state that lives in the daemon's memory
	// — whether it is mid-dwell on REALITY, and at what backoff — and guessing
	// here would yank traffic onto a leg the supervisor undoes a tick later.
	if want == utils.LegAuto {
		fmt.Println("✔ Leg → auto — mole chooses again; it reconciles within a minute.")
		return nil
	}

	if _, err := clash.TestDelay(target, "https://www.gstatic.com/generate_204", 5000); err != nil {
		fmt.Printf("   (pre-warm of %s failed: %v — switching anyway)\n", target, err)
	}
	if err := clash.SelectProxy(core.ProxySelectorTag, target); err != nil {
		return fmt.Errorf("select %s: %w (pin is saved; the supervisor will apply it within a minute)", target, err)
	}
	switch want {
	case utils.LegReality:
		fmt.Printf("✔ Leg → VLESS+REALITY over TCP/443 (pinned) via %s\n", target)
		fmt.Println("   The automatic fallback to hy2 is disarmed while this pin is set; \"mole ceiling\" has nothing to act on.")
	case utils.LegHy2:
		fmt.Printf("✔ Leg → hysteria2 over UDP/443 (pinned) via %s\n", target)
		fmt.Println("   The REALITY primary is bypassed and the automatic return to it is disarmed while this pin is set.")
	}
	fmt.Println("   No reconnect — TUN and existing connections untouched.")
	return nil
}

// currentRung is the ladder rung hy2 should return to: the ceiling pin when it
// names a real rung, otherwise whatever the clock asks for. The supervisor's
// self-heal backoff is deliberately not consulted — it lives in daemon memory
// and is re-derived on the next tick anyway.
func currentRung(srv *Server) int {
	sched := srv.Schedule()
	if pin := utils.ReadCeiling(); pin > 0 && sched.HasRung(pin) {
		return pin
	}
	_, _, down := sched.Profile(time.Now())
	return down
}

func printLeg(srv *Server) {
	pin := utils.ReadLegMode()
	switch pin {
	case utils.LegAdaptive:
		fmt.Println("Leg:     adaptive with automatic failover")
		st, err := utils.ReadState()
		if err == nil && st.Server == srv.Name && utils.IsRunning(st.PID) && st.MasquePrimary {
			printLaunch(st)
		} else if err != nil || st.Server != srv.Name || !utils.IsRunning(st.PID) || !st.AdaptiveLeg {
			fmt.Println("         Waiting for a compatible dual-transport supervisor to apply the mode.")
		} else if utils.ReadCeilingSetting().Tune {
			if st.StartupMember != "" {
				printLaunch(st)
			} else {
				fmt.Println("         Startup selection pending the next normal start. The running daemon keeps its existing policy.")
			}
		}
	case utils.LegReality:
		fmt.Println("Leg:     reality (pinned) — VLESS+REALITY over TCP/443; fallback to hy2 disarmed")
	case utils.LegHy2:
		fmt.Println("Leg:     hy2 (pinned) — hysteria2 over UDP/443; the REALITY primary is bypassed")
	default:
		fmt.Println("Leg:     auto — REALITY primary; mole falls back to the hy2 ladder when it measures TCP/443 specifically failing")
	}

	// The live selector is the truth about what traffic is on right now, and it
	// can differ from the pin for a whole minute after `mole leg` on a daemon
	// that has not ticked yet. Print both rather than picking one.
	clash := core.NewClashClient("127.0.0.1:9090")
	if now, err := clash.Selection(core.ProxySelectorTag); err == nil {
		label := "Live:"
		if now == core.MasqueEndpoint {
			fmt.Printf("%-10s CONNECT-IP (HTTP/3, UDP/8443)\n", label)
		} else if now == core.RealityLegTag {
			fmt.Printf("%-10s VLESS+REALITY (TCP/443)\n", label)
		} else {
			fmt.Printf("%-10s hysteria2 (UDP/443) via %s\n", label, now)
		}
	}

	// The number that justifies a switch, so the decision is not taken blind.
	// See utils.DialSamples: the fresh-dial arm is the only instrument that
	// sees the failure REALITY answers.
	if st, err := utils.ReadState(); err == nil {
		fmt.Printf("Dials:   %s\n", dialStatus(st))
	}

	if srv.StandbyURI() == "" {
		fmt.Printf("         %s has no REALITY leg; redeploy to get one.\n", srv.Name)
	}
	fmt.Println("         mole leg reality   hold TCP (the primary; disarms the fallback)")
	fmt.Println("         mole leg hy2       hold UDP (Brutal ladder; bypasses the primary)")
	fmt.Println("         mole leg adaptive  choose a transport with automatic failover")
	fmt.Println("         mole leg auto      back to automatic")
}

func printLaunch(st *utils.State) {
	if st.MasqueStatus != "" {
		mode := "hybrid"
		if st.MasquePrimary {
			mode = "primary"
		}
		fmt.Printf("   CONNECT-IP %s %s\n", mode, st.MasqueStatus)
	}
	if st.StartupMember == "" {
		return
	}
	detail := ""
	if st.StartupElapsedMs > 0 {
		detail = fmt.Sprintf(", %d ms to verified exit", st.StartupElapsedMs)
	}
	fmt.Printf("   Startup: %s (%s%s)\n", st.StartupMember, st.StartupSource, detail)
}
