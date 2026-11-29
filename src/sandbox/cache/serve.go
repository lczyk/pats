package cache

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/lczyk/pats/src/sandbox/proxy"
)

// Options configures Serve.
type Options struct {
	Config Config
	Dir    string // the store; the caller makes and removes a temporary one
	Listen string // default :8081
	Chain  *proxy.Chain
	Log    io.Writer // one json line per request an entry covered
	Ready  io.Writer // where "listening <addr>" goes once the port is open
}

// Serve runs the cache until ctx is done.
func Serve(ctx context.Context, o Options) error {
	if o.Dir == "" {
		return errors.New("no store directory")
	}
	s, err := New(o.Config, o.Dir, o.Chain, o.Log)
	if err != nil {
		return err
	}
	if o.Chain != nil {
		if err := o.Chain.Reach(ctx, 10*time.Second); err != nil {
			return err
		}
	}
	addr := o.Listen
	if addr == "" {
		addr = ":8081"
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	if o.Ready != nil {
		fmt.Fprintf(o.Ready, "listening %s\n", ln.Addr())
	}
	srv := &http.Server{Handler: s, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
