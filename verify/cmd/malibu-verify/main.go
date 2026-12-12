// Command malibu-verify is the Malibu name of the buyer-side verifier. It is a
// thin entrypoint over the same CLI as cmd/macprovider-verify (kept for
// backward compatibility): receipt verification by default, and the `tee`
// subcommand for TEE gateway attestation.
package main

import (
	"io"
	"os"
	"strings"

	"github.com/augstar/macprovider/verify/internal/cli"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "tee" {
		os.Exit(cli.RunTEE(os.Args[2:], os.Stdout, os.Stderr))
	}
	os.Exit(cli.Run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr, os.Getenv))
}

func run(args []string, stdout, stderr io.Writer, getenv func(string) string) int {
	if len(args) > 0 && args[0] == "tee" {
		return cli.RunTEE(args[1:], stdout, stderr)
	}
	return cli.Run(args, strings.NewReader(""), stdout, stderr, getenv)
}
