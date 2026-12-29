package cmd

import (
	"fmt"
	"strings"
	"time"

	"github.com/LeonTing1010/mole/core"
	"github.com/LeonTing1010/mole/utils"
	"github.com/spf13/cobra"
)

func init() {
	rootCmd.AddCommand(&cobra.Command{
		Use: "interactive [on|off]", Short: "Isolate chat and search connections on adaptive HY2",
		Args: cobra.MaximumNArgs(1), RunE: runInteractive,
	})
}

func (p startupPaths) interactiveTag(s core.BandwidthSchedule) string {
	set := utils.ReadCeilingSetting()
	if p.hy2.uri == "" || p.reality.uri == "" || !set.Tune || utils.ReadLegMode() != utils.LegAdaptive || !utils.InteractiveEnabled() ||
		!s.HasRung(set.Down) || set.Down < 4*core.WebDown {
		return ""
	}
	return fmt.Sprintf("web-%x", time.Now().UnixNano())
}

func runInteractive(_ *cobra.Command, args []string) error {
	if len(args) > 0 {
		if args[0] != "on" && args[0] != "off" {
			return fmt.Errorf("expected on or off")
		}
		if err := utils.SetInteractive(args[0] == "on"); err != nil {
			return err
		}
		fmt.Println("Saved. Enabling needs a normal start with leg adaptive and ceiling tune. Disabling takes effect on the next scheduler tick.")
		return nil
	}
	fmt.Printf("Interactive preference: %t\n", utils.InteractiveEnabled())
	pid, err := utils.ReadPID()
	if err != nil || !utils.IsRunning(pid) {
		fmt.Println("Live: daemon unavailable")
		return nil
	}
	if liveMasquePrimary() {
		fmt.Println("Live: HY2 split inactive in CONNECT-IP primary mode.")
		return nil
	}
	c := core.NewClashClient("127.0.0.1:9090")
	member, err := c.Selection(core.ProxySelectorTag)
	if err != nil {
		return err
	}
	web, err := c.Selection(core.WebSelector)
	if err != nil {
		fmt.Println("Live: interactive selector unavailable")
		return nil
	}
	fmt.Println("Live:", interactiveLive(member, web))
	return nil
}

func interactiveLive(member, web string) string {
	down, up := core.BandwidthRungMbps(member), core.InteractiveUp(member)
	split := core.SplitMember(member)
	dedicated := strings.HasPrefix(web, "web-")
	switch {
	case split != dedicated || !split && web != core.ProxySelectorTag:
		return "selector mismatch"
	case down > 0 && member == core.NativeMember(down, true):
		return fmt.Sprintf("HY2 aggregate %d Mbps down, including web %d Mbps, native upload", down, core.WebDown)
	case down > 0 && member == core.NativeMember(down, false):
		return fmt.Sprintf("shared HY2 %d Mbps down, native upload", down)
	case split && up > 0:
		return fmt.Sprintf("HY2 aggregate %d/%d Mbps, including web %d/%d Mbps (down/up)", down, up, core.WebDown, core.WebUp)
	case up > 0:
		return fmt.Sprintf("shared HY2 %d/%d Mbps (down/up)", down, up)
	default:
		return "sharing the primary path"
	}
}
