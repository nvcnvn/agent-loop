//go:build pg

package pg

import (
	"context"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// silent is a connection that stops passing on what it receives, as when the network drops its packets.
type silent struct {
	net.Conn
	since *atomic.Bool
}

func (s silent) Read(b []byte) (int, error) {
	for {
		n, err := s.Conn.Read(b)
		if err != nil || !s.since.Load() {
			return n, err
		}
	}
}

func TestPg_SilentListenConnectionIsReplaced(t *testing.T) {
	dsn := os.Getenv("AGENT_LOOP_PG_DSN")
	if dsn == "" {
		t.Fatal("AGENT_LOOP_PG_DSN not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	var dials atomic.Int32
	quiet := make([]atomic.Bool, 100)
	dial := cfg.ConnConfig.DialFunc
	cfg.ConnConfig.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := dial(ctx, network, addr)
		return silent{c, &quiet[dials.Add(1)-1]}, err
	}
	listening, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer listening.Close()
	n := newNotifier(listening)
	n.pingAfter = 50 * time.Millisecond
	defer n.close()
	woken, stop := n.watch(eventsChannel, "r")
	defer stop()
	wait := func(why string) {
		t.Helper()
		select {
		case <-woken:
		case <-ctx.Done():
			t.Fatal(why)
		}
	}
	wait("the listener did not connect")
	time.Sleep(200 * time.Millisecond)
	if dials.Load() != 1 {
		t.Fatalf("%d connections while the first one works", dials.Load())
	}
	quiet[0].Store(true)
	wait("a silent connection was not replaced")
	// The next one, after the cancel request to the first, is silent while it connects.
	quiet[dials.Load()+1].Store(true)
	quiet[dials.Load()-1].Store(true)
	for replaced := dials.Load() + 3; dials.Load() < replaced; time.Sleep(10 * time.Millisecond) {
		if ctx.Err() != nil {
			t.Fatal("a connection that was silent from the start was not replaced")
		}
	}
}
