package cmd

import (
	"fmt"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/spf13/cobra"

	"github.com/anusara-bemal/zlt_xloader/internal/telnet"
	"github.com/anusara-bemal/zlt_xloader/pkg/safety"
)

// The firmware keeps the "monthly" Traffic counters in NVRAM (monthly_tx_bytes,
// monthly_rx_bytes, monthly_time) and stores the month they belong to in the
// NVRAM variable `date_month`. Whenever the firmware sees date_month differ
// from the current month it clears those counters and stamps the new month.
//
// By keeping date_month pinned to the router's current month we prevent that
// comparison from ever failing, so the Data Management counter accumulates
// continuously instead of being zeroed on the 1st of every month.
const (
	monthSyncMarker = "zlt_xloader_date_month_sync"
	monthSyncScript = "/etc/" + monthSyncMarker + ".sh"
	monthSyncCron   = "/etc/crontabs/root"
)

var (
	dataContinuousRemove   bool
	dataContinuousInterval int
)

var dataContinuousCmd = &cobra.Command{
	Use:   "data-continuous",
	Short: "Keep the Data Management counter continuous (no monthly reset)",
	Long: `Stops the router's monthly traffic-counter reset so the "Data
Management" usage figure keeps accumulating instead of returning to 0 MB on
the 1st of every month.

The firmware stores the monthly counters (monthly_tx_bytes, monthly_rx_bytes,
monthly_time) together with the NVRAM marker ` + "`date_month`" + `. When the
marker no longer matches the current month the counters are cleared. This
command installs a tiny script that keeps ` + "`date_month`" + ` equal to the
router's current month, via cron, and persists it across reboots through
/etc/rc. The configured data-plan size and alert thresholds are left alone.

Use --remove to undo the change and restore normal monthly reset behaviour.

This is firmware-dependent: verify with "nv get date_month" and compare the
"Used" value across a month boundary (the counter logic itself lives in the
firmware binary, not in the web UI).`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if app.DryRun {
			log.Warn("DRY-RUN: no changes will be written")
		} else if !safety.Confirm("Keep the data-use counter continuous (disable monthly reset)?", app.Yes) {
			return fmt.Errorf("aborted by operator")
		}

		client, err := ensureShell()
		if err != nil {
			return err
		}
		defer client.Close()
		_, _ = client.Expect("# ", 3*time.Second)

		fmt.Println("=== Current data counters ===")
		for _, key := range []string{
			"date_month", "monthly_tx_bytes", "monthly_rx_bytes",
			"monthly_time", "data_volume_limit_switch",
			"data_volume_limit_size", "data_volume_limit_unit",
		} {
			command := "nv get " + key
			out, err := dataRun(client, command, 4*time.Second)
			if err != nil {
				log.Debugf("[data-continuous] %s: %v", command, err)
				continue
			}
			value := cleanShellOutput(out, command)
			if value == "" {
				value = "-"
			}
			fmt.Printf("  %-26s %s\n", key, value)
		}

		if dataContinuousRemove {
			return dataContinuousUninstall(client)
		}
		return dataContinuousInstall(client)
	},
}

// dataRun executes a shell command on the router and wraps failures.
func dataRun(client *telnet.Client, command string, timeout time.Duration) (string, error) {
	out, err := client.Run(command, "# ", timeout)
	if err != nil {
		return "", fmt.Errorf("%s: %w", command, err)
	}
	return out, nil
}

func dataContinuousInstall(client *telnet.Client) error {
	cronLine := fmt.Sprintf("*/%d * * * * %s >/dev/null 2>&1", dataContinuousInterval, monthSyncScript)
	if dataContinuousInterval < 1 || dataContinuousInterval > 59 {
		return fmt.Errorf("--interval must be between 1 and 59 minutes")
	}

	steps := []string{
		// The script itself. Single quotes keep $(date +%m) literal on the
		// router; cron's shell expands it each time the script runs.
		"echo '#!/bin/sh' > " + monthSyncScript,
		"echo '# " + monthSyncMarker + " - keep NVRAM date_month on the current month' >> " + monthSyncScript,
		"echo 'nv set date_month=$(date +%m)' >> " + monthSyncScript,
		"chmod +x " + monthSyncScript,
		"mkdir -p /etc/crontabs",
		"grep -v '" + monthSyncMarker + "' " + monthSyncCron + " > /tmp/zlt_cron 2>/dev/null; cat /tmp/zlt_cron > " + monthSyncCron,
		"echo '" + cronLine + "' >> " + monthSyncCron,
		"crond 2>/dev/null",
		// Persist across reboot via the same /etc/rc hook used by optimize.
		"grep -v '" + monthSyncMarker + "' /etc/rc > /tmp/zlt_rc 2>/dev/null; cat /tmp/zlt_rc > /etc/rc",
		"echo '# " + monthSyncMarker + " - keep monthly data counter continuous' >> /etc/rc",
		"echo '[ -x " + monthSyncScript + " ] && " + monthSyncScript + "' >> /etc/rc",
		"echo 'crond 2>/dev/null' >> /etc/rc",
		"nv save",
	}

	fmt.Println()
	fmt.Println("=== Installing continuous data counter ===")
	for _, step := range steps {
		if app.DryRun {
			log.Infof("would run: %s", step)
			continue
		}
		if _, err := dataRun(client, step, 5*time.Second); err != nil {
			// A missing crond binary on some builds is not fatal: the boot
			// hook and script are still installed and will run when present.
			log.WithError(err).Warnf("command failed: %s", step)
			continue
		}
		fmt.Printf("  %s\n", step)
	}

	// Apply immediately in this session as well.
	if !app.DryRun {
		if _, err := dataRun(client, monthSyncScript, 5*time.Second); err != nil {
			log.WithError(err).Warn("initial date_month sync failed")
		}
	}

	fmt.Println()
	fmt.Println("Data Management usage should now keep accumulating across months.")
	fmt.Printf("Verify with: zlt_xloader data-continuous --target %s --dry-run=false\n", app.Target)
	return nil
}

func dataContinuousUninstall(client *telnet.Client) error {
	steps := []string{
		"grep -v '" + monthSyncMarker + "' " + monthSyncCron + " > /tmp/zlt_cron 2>/dev/null; cat /tmp/zlt_cron > " + monthSyncCron,
		"grep -v '" + monthSyncMarker + "' /etc/rc > /tmp/zlt_rc 2>/dev/null; cat /tmp/zlt_rc > /etc/rc",
		"rm -f " + monthSyncScript,
		"nv set date_month=$(date +%m)",
		"nv save",
	}

	fmt.Println()
	fmt.Println("=== Removing continuous data counter ===")
	for _, step := range steps {
		if app.DryRun {
			log.Infof("would run: %s", step)
			continue
		}
		if _, err := dataRun(client, step, 5*time.Second); err != nil {
			log.WithError(err).Warnf("command failed: %s", step)
			continue
		}
		fmt.Printf("  %s\n", step)
	}
	fmt.Println()
	fmt.Println("Normal monthly reset behaviour restored.")
	return nil
}

func init() {
	dataContinuousCmd.Flags().BoolVar(&dataContinuousRemove, "remove", false, "remove the hook and restore monthly reset")
	dataContinuousCmd.Flags().IntVar(&dataContinuousInterval, "interval", 1, "cron sync interval in minutes (1-59)")
	rootCmd.AddCommand(dataContinuousCmd)
}
