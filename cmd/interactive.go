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
		!s.HasRung(set.Down) || core.InteractiveRate(set.Down, s.RungUp(set.Down), false).Tag == "" {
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
	if up := core.InteractiveUp(member); core.SplitMember(member) && strings.HasPrefix(web, "web-") {
		fmt.Printf("Live: HY2 aggregate %d/%d Mbps, including web %d/%d Mbps (down/up)\n", core.BandwidthRungMbps(member), up, core.WebDown, core.WebUp)
	} else if up > 0 && !core.SplitMember(member) && web == core.ProxySelectorTag {
		fmt.Printf("Live: shared HY2 %d/%d Mbps (down/up)\n", core.BandwidthRungMbps(member), up)
	} else if web == core.ProxySelectorTag {
		fmt.Println("Live: sharing the primary path")
	} else {
		fmt.Println("Live: selector mismatch")
	}
	return nil
}
