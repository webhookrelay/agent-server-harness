// Command relayagent runs the Webhook Relay agent from a terminal, and serves
// it over HTTP.
//
// Everything it does lives in examples/whr-agent: the assembly a backend would
// copy is in that package, and the terminal plumbing is in its cli
// sub-package. This file exists so `go install ./cmd/relayagent` still gives
// you the binary.
package main

import (
	"os"

	"github.com/webhookrelay/agent-server-harness/examples/whr-agent/cli"
)

func main() { os.Exit(cli.Main(os.Args[1:])) }
