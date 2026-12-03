// dupe-agent runs inside every guest. The kernel starts it as PID 1
// (init=/usr/local/bin/dupe-agent); it sets up the system, then re-runs
// itself as a child that serves the agent API over vsock.
package main

import (
	"log"
	"os"
)

func main() {
	log.SetFlags(0)
	log.SetPrefix("dupe-agent: ")
	if os.Getpid() == 1 {
		runInit()
		return
	}
	if err := serve(); err != nil {
		log.Fatal(err)
	}
}
