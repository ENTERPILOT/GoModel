package run

import (
	"flag"
	"fmt"
	"io"
	"time"
)

const (
	defaultHealthTimeout = 2 * time.Second
	// defaultReadyTimeout is larger than the server's per-probe readinessProbeTimeout
	// so a slow dependency yields a clean not_ready/degraded response instead of
	// the client cutting the connection first.
	defaultReadyTimeout = 4 * time.Second
)

type cliOptions struct {
	Version       bool
	Health        bool
	HealthTimeout time.Duration
	Ready         bool
	ReadyTimeout  time.Duration
	Reload        bool
	// Open starts the gateway and opens the dashboard in the default browser.
	Open bool
	// PluginArgs is non-nil when the first argument is the "plugin"
	// subcommand; it holds the arguments after it.
	PluginArgs []string
	// MigrateArgs is non-nil when the first argument is the "migrate"
	// subcommand; it holds the arguments after it.
	MigrateArgs []string
	// SecretsArgs is non-nil when the first argument is the "secrets"
	// subcommand; it holds the arguments after it.
	SecretsArgs []string
	// ConfigArgs is non-nil when the first argument is the "config"
	// subcommand; it holds the arguments after it.
	ConfigArgs []string
	// StorageArgs is non-nil when the first argument is the "storage"
	// subcommand; it holds the arguments after it.
	StorageArgs []string
}

func parseCLI(productName string, args []string, output io.Writer) (cliOptions, error) {
	var opts cliOptions
	if len(args) > 0 && args[0] == pluginCommand {
		opts.PluginArgs = append([]string{}, args[1:]...)
		return opts, nil
	}
	if len(args) > 0 && args[0] == migrateCommand {
		opts.MigrateArgs = append([]string{}, args[1:]...)
		return opts, nil
	}
	if len(args) > 0 && args[0] == secretsCommand {
		opts.SecretsArgs = append([]string{}, args[1:]...)
		return opts, nil
	}
	if len(args) > 0 && args[0] == configCommand {
		opts.ConfigArgs = append([]string{}, args[1:]...)
		return opts, nil
	}
	if len(args) > 0 && args[0] == storageCommand {
		opts.StorageArgs = append([]string{}, args[1:]...)
		return opts, nil
	}
	flags := flag.NewFlagSet(productName, flag.ContinueOnError)
	flags.SetOutput(output)
	flags.Usage = func() {
		fmt.Fprintf(output, "Usage:\n  %[1]s [flags]\n  %[1]s plugin build|inspect ... (see \"%[1]s plugin help\")\n  %[1]s migrate litellm ... (see \"%[1]s migrate help\")\n  %[1]s secrets reencrypt ... (see \"%[1]s secrets help\")\n  %[1]s config export (see \"%[1]s config help\")\n  %[1]s storage vacuum ... (see \"%[1]s storage help\")\n\nFlags:\n", productName)
		flags.PrintDefaults()
	}
	flags.BoolVar(&opts.Version, "version", false, "Print version information")
	flags.BoolVar(&opts.Health, "health", false, "Check the local GoModel health (liveness) endpoint and exit")
	flags.DurationVar(&opts.HealthTimeout, "health-timeout", defaultHealthTimeout, "Timeout for --health")
	flags.BoolVar(&opts.Ready, "ready", false, "Check the local GoModel readiness endpoint and exit")
	flags.DurationVar(&opts.ReadyTimeout, "ready-timeout", defaultReadyTimeout, "Timeout for --ready")
	flags.BoolVar(&opts.Reload, "reload", false, "Tell the running GoModel to reload its configuration and exit")
	flags.BoolVar(&opts.Open, "open", false, "Start GoModel and open the dashboard in the default browser")
	if err := flags.Parse(args); err != nil {
		return opts, err
	}
	if flags.NArg() > 0 {
		return opts, fmt.Errorf("unexpected arguments: %v", flags.Args())
	}
	return opts, nil
}
