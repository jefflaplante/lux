package cmd

import (
	"os"
	"time"

	"github.com/jefflaplante/lux/internal/energy"
	"github.com/jefflaplante/lux/internal/luxplugin"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

// Version is lux's version, set at build time (see the Makefile).
var Version = "dev"

var conduitCmd = &cobra.Command{
	Use:   "conduit [--dir DIR] manifest|call <tool>|view <name>",
	Short: "Serve lux as a Conduit plugin",
	Long: `The gateway runs lux this way: the request is JSON on stdin and the
answer JSON on stdout. The dongle's address comes from LUX_HOST and
LUX_PORT, as for every other command.

Try it by hand:
  lux conduit manifest
  echo '{}' | lux conduit call status
  lux conduit view now`,
	DisableFlagParsing: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		dir := ""
		if len(args) >= 2 && args[0] == "--dir" {
			dir, args = args[1], args[2:]
		}
		port := viper.GetInt("port")
		if port == 0 {
			port = defaultPort
		}
		d := energy.Dongle{Host: viper.GetString("host"), Port: port}
		return luxplugin.New(Version, dir, time.Now, d).Main(args, os.Stdin, os.Stdout)
	},
}

func init() {
	rootCmd.AddCommand(conduitCmd)
}
