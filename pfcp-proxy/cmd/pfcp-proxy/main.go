// Command pfcp-proxy runs the N4 proxy.
//
//	pfcp-proxy -upf edge=192.168.113.2 -upf central=192.168.123.2
//
// The first -upf is active unless -active says otherwise. The proxy's own
// Node ID / F-SEID address is detected from the route toward the active UPF
// unless -node-ip is given.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/mehmetmertbese/pfcp-proxy/proxy"
)

type upfFlags []proxy.UPFConfig

func (u *upfFlags) String() string { return fmt.Sprint(*u) }

func (u *upfFlags) Set(v string) error {
	name, addr, ok := strings.Cut(v, "=")
	if !ok || name == "" {
		return fmt.Errorf("want name=ip[:port], got %q", v)
	}
	if net.ParseIP(addr) != nil { // bare IPv4 or IPv6 address: default PFCP port
		addr = net.JoinHostPort(addr, "8805")
	}
	a, err := net.ResolveUDPAddr("udp", addr)
	if err != nil {
		return err
	}
	*u = append(*u, proxy.UPFConfig{Name: name, Addr: a})
	return nil
}

// routeSourceIP returns the local address the kernel would use toward dst.
func routeSourceIP(dst *net.UDPAddr) (net.IP, error) {
	c, err := net.DialUDP("udp", nil, dst) // no packet is sent
	if err != nil {
		return nil, err
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).IP, nil
}

func main() {
	var upfs upfFlags
	listen := flag.String("listen", ":8805", "N4 listen address (both SMF and UPF side)")
	nodeIP := flag.String("node-ip", "", "proxy Node ID / F-SEID IP (default: source IP toward the active UPF)")
	active := flag.String("active", "", "name of the UPF that holds new sessions (default: first -upf)")
	httpAddr := flag.String("http", ":8081", "status API address (empty to disable)")
	hb := flag.Duration("hb", 5*time.Second, "heartbeat interval toward UPFs")
	flag.Var(&upfs, "upf", "UPF as name=ip[:port] (repeatable)")
	flag.Parse()

	logger := log.New(os.Stderr, "pfcp-proxy ", log.LstdFlags|log.Lmicroseconds)
	if len(upfs) == 0 {
		logger.Fatal("at least one -upf is required")
	}
	la, err := net.ResolveUDPAddr("udp", *listen)
	if err != nil {
		logger.Fatal(err)
	}

	cfg := proxy.Config{Listen: la, UPFs: upfs, Active: *active, HeartbeatInterval: *hb, Logger: logger}
	if *nodeIP != "" {
		cfg.NodeIP = net.ParseIP(*nodeIP)
		if cfg.NodeIP == nil {
			logger.Fatalf("bad -node-ip %q", *nodeIP)
		}
	} else {
		target := upfs[0].Addr
		for _, u := range upfs {
			if u.Name == *active {
				target = u.Addr
			}
		}
		if cfg.NodeIP, err = routeSourceIP(target); err != nil {
			logger.Fatalf("detect node IP: %v (use -node-ip)", err)
		}
	}

	p, err := proxy.New(cfg)
	if err != nil {
		logger.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if *httpAddr != "" {
		srv := &http.Server{Addr: *httpAddr, Handler: p.Handler()}
		go func() {
			if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				logger.Printf("status API: %v", err)
			}
		}()
		go func() { <-ctx.Done(); srv.Close() }()
		logger.Printf("status API on %s", *httpAddr)
	}
	if err := p.Run(ctx); err != nil {
		logger.Fatal(err)
	}
}
