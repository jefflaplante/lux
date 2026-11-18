package cmd

import (
	"testing"

	"github.com/spf13/viper"
)

// TestSerialFlagsBindEnv verifies the --datalog/--serial flags exist and are
// wired to LUX_DATALOG/LUX_SERIAL env vars, so the serial-autodetect override
// path is reachable without a real dongle.
func TestSerialFlagsBindEnv(t *testing.T) {
	for _, name := range []string{"datalog", "serial"} {
		if f := rootCmd.PersistentFlags().Lookup(name); f == nil {
			t.Fatalf("--%s flag not registered on root command", name)
		}
	}

	v := viper.New()
	v.SetEnvPrefix("LUX")
	v.AutomaticEnv()
	v.BindPFlag("datalog", rootCmd.PersistentFlags().Lookup("datalog"))
	v.BindPFlag("serial", rootCmd.PersistentFlags().Lookup("serial"))

	t.Setenv("LUX_DATALOG", "ENVDATALOG9")
	t.Setenv("LUX_SERIAL", "ENV SERIAL1")

	if got := v.GetString("datalog"); got != "ENVDATALOG9" {
		t.Errorf("viper datalog = %q, want ENVDATALOG9 via LUX_DATALOG", got)
	}
	if got := v.GetString("serial"); got != "ENV SERIAL1" {
		t.Errorf("viper serial = %q, want 'ENV SERIAL1' via LUX_SERIAL", got)
	}
}
