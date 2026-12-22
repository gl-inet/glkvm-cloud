//go:build linux

package server

import (
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/rs/zerolog/log"
)

// startReaper collects orphaned processes when rttys is PID 1, as it is in the
// container. The kernel makes PID 1 the parent of every orphan and nothing
// else waits for them: the image's healthcheck runs busybox wget, which leaves
// its ssl_client behind on every run, and each one stayed a zombie until the
// container reached its process limit. rttys starts no processes of its own,
// so waiting for any child takes nothing from anyone.
func startReaper() {
	if os.Getpid() != 1 {
		return
	}
	go reapLoop()
}

func reapLoop() {
	c := make(chan os.Signal, 1)
	signal.Notify(c, syscall.SIGCHLD)

	// A signal is lost while one is pending, so sweep now and then as well.
	// The first sweep collects what the entrypoint script left behind.
	t := time.NewTicker(time.Minute)
	defer t.Stop()

	for {
		if n := reapChildren(); n > 0 {
			log.Debug().Int("count", n).Msg("reaped orphaned processes")
		}

		select {
		case <-c:
		case <-t.C:
		}
	}
}

// reapChildren waits for every child that has exited, without blocking, and
// returns how many there were.
func reapChildren() int {
	n := 0

	for {
		var ws syscall.WaitStatus

		pid, err := syscall.Wait4(-1, &ws, syscall.WNOHANG, nil)
		if err == syscall.EINTR {
			continue
		}
		if err != nil || pid <= 0 {
			return n
		}
		n++
	}
}
