// runq-hub keeps and runs runq's jobs on homelab. "serve" is the hub; the other verbs ask it something
// and are what runq on the Mac calls over ssh.
package main

import (
	"context"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/hmrdkn-labs/runq/internal/hub"
)

func main() {
	log.SetFlags(0) // the journal has the time
	home, err := os.UserHomeDir()
	if err != nil {
		log.Fatal(err)
	}
	dir := filepath.Join(home, ".local/share/runq-hub")
	args := os.Args[1:]
	if len(args) == 1 && args[0] == "serve" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := hub.Serve(ctx, dir); err != nil {
			log.Fatal(err)
		}
		return
	}
	if len(args) == 0 {
		args = []string{""}
	}
	if args[0] == "wait" {
		// The Mac keeps this open. When it is gone, nobody waits any more.
		go func() { io.Copy(io.Discard, os.Stdin); os.Exit(hub.NoHub) }()
	}
	os.Exit(hub.Ask(dir, args, os.Stdin, os.Stdout, os.Stderr))
}
