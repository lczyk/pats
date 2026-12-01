package cache

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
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
	addr := o.Listen
	if addr == "" {
		addr = ":8081"
	}
	// the cache never dials itself: its loopback, which is its own and no
	// sandbox's, and the address it listens on, or with a wildcard every
	// address of its own.
	o.Config.Refuse = append(o.Config.Refuse, netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128"))
	if ap, err := netip.ParseAddrPort(addr); err == nil && !ap.Addr().IsUnspecified() {
		o.Config.Refuse = append(o.Config.Refuse, netip.PrefixFrom(ap.Addr(), ap.Addr().BitLen()))
	} else if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok {
				if ip, ok := netip.AddrFromSlice(ipn.IP); ok {
					o.Config.Refuse = append(o.Config.Refuse, netip.PrefixFrom(ip.Unmap(), ip.Unmap().BitLen()))
				}
			}
		}
	}
	s, err := New(o.Config, o.Dir, o.Chain, o.Log)
	if err != nil {
		return err
	}
	defer s.closeProbe()
	if o.Chain != nil {
		if err := o.Chain.Reach(ctx, 10*time.Second); err != nil {
			return err
		}
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	if o.Ready != nil {
		fmt.Fprintf(o.Ready, "listening %s\n", ln.Addr())
	}
	srv := &http.Server{Handler: s, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		// the terminated connections were hijacked: the outer server no
		// longer waits on them.
		done := make(chan struct{})
		go func() { _ = s.Shutdown(sctx); close(done) }()
		_ = srv.Shutdown(sctx)
		<-done
	}()
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	// Serve returns as soon as the listener closes: the requests in flight
	// get their grace, and their log lines, before the process goes.
	<-stopped
	return nil
}
