package cmd

import (
	"fmt"
	"os"

	"github.com/jefflaplante/lux/internal/lux"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

const defaultPort = 8000

var rootCmd = &cobra.Command{
	Use:   "lux",
	Short: "EG4 inverter CLI via LuxPower TCP protocol",
	Long: `lux communicates with EG4 inverters via the LuxPower TCP protocol.

It connects to the WiFi dongle's TCP port to read sensor data and
write configuration registers — battery schedules, charge/discharge
modes, SOC limits — without depending on SolarAssistant or the cloud.`,
}

func Execute() {
	if err := rootCmd.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(1)
	}
}

func init() {
	rootCmd.PersistentFlags().String("host", "", "dongle IP address (env: LUX_HOST) [required]")
	rootCmd.PersistentFlags().Int("port", defaultPort, "dongle TCP port (env: LUX_PORT)")

	// Serial overrides. Empty (the default) means: learn the datalog and
	// inverter serials from the first broadcast frames after connecting.
	// Set them explicitly only if autodetection is unreliable on your unit.
	rootCmd.PersistentFlags().String("datalog", "", "datalogger serial override (env: LUX_DATALOG; default: autodetect)")
	rootCmd.PersistentFlags().String("serial", "", "inverter serial override (env: LUX_SERIAL; default: autodetect)")

	// Bind env vars with LUX_ prefix
	viper.SetEnvPrefix("LUX")
	viper.AutomaticEnv()
	viper.BindPFlag("host", rootCmd.PersistentFlags().Lookup("host"))
	viper.BindPFlag("port", rootCmd.PersistentFlags().Lookup("port"))
	viper.BindPFlag("datalog", rootCmd.PersistentFlags().Lookup("datalog"))
	viper.BindPFlag("serial", rootCmd.PersistentFlags().Lookup("serial"))

	rootCmd.SilenceUsage = true
	rootCmd.SilenceErrors = true
}

func newClient(cmd *cobra.Command) (*lux.Client, error) {
	host := viper.GetString("host")
	if host == "" {
		return nil, fmt.Errorf("--host or LUX_HOST is required")
	}
	port := viper.GetInt("port")
	client := lux.NewClient(host, port, viper.GetString("datalog"), viper.GetString("serial"))
	if err := client.Connect(); err != nil {
		return nil, fmt.Errorf("connect to %s:%d: %w", host, port, err)
	}
	return client, nil
}
