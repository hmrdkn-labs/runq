// runq-gate is the only program that homelab's key can start on the workstation, whatever it asks for.
package main

import (
	"log"
	"os"

	"github.com/hmrdkn-labs/runq/internal/away/server"
)

func main() {
	home, err := os.UserHomeDir()
	if err != nil {
		log.Fatal(err)
	}
	os.Exit(server.Gate(home, os.Getenv("SSH_ORIGINAL_COMMAND"), os.Stdin, os.Stdout, os.Stderr))
}
