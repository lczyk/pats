package sandbox

import (
	"context"
	"errors"
	"os"
	"syscall"
	"time"
)

const flockRetry = 50 * time.Millisecond

// Flock takes the advisory lock on f, exclusive or shared, waiting until ctx
// ends. blocking flock(2) ignores context cancellation, so this polls with
// LOCK_NB instead.
func Flock(ctx context.Context, f *os.File, exclusive bool) error {
	how := syscall.LOCK_SH | syscall.LOCK_NB
	if exclusive {
		how = syscall.LOCK_EX | syscall.LOCK_NB
	}
	for {
		err := syscall.Flock(int(f.Fd()), how)
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(flockRetry):
		}
	}
}
