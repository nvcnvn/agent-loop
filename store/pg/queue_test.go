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

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/store"
)

// cutOff is a connection that stops passing on what it is told once left writes were.
type cutOff struct {
	net.Conn
	left *atomic.Int32
}

func (c cutOff) Write(b []byte) (int, error) {
	if c.left.Add(-1) < 0 {
		return len(b), nil
	}
	return c.Conn.Write(b)
}

func TestPg_ProcessThatGoesSilentWhileClaimingHoldsUpNobody(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	good, err := New(ctx, os.Getenv("AGENT_LOOP_PG_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	defer good.Close()
	if err := good.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	sid, err := good.CreateSession(ctx, store.Session{TenantID: core.DefaultTenant, CreatedBy: core.DefaultPrincipal})
	if err != nil {
		t.Fatal(err)
	}
	for writes := range int32(6) {
		if _, err := good.CreateRun(ctx, store.Run{TenantID: core.DefaultTenant, SessionID: sid, Status: core.RunQueued}); err != nil {
			t.Fatal(err)
		}
		cfg, _ := pgxpool.ParseConfig(os.Getenv("AGENT_LOOP_PG_DSN"))
		var left atomic.Int32
		left.Store(1000)
		dial := cfg.ConnConfig.DialFunc
		conns := make(chan net.Conn, 100)
		cfg.ConnConfig.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, err := dial(ctx, network, addr)
			conns <- c
			return cutOff{c, &left}, err
		}
		cfg.MaxConns = 1
		pool, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := pool.Ping(ctx); err != nil {
			t.Fatal(err)
		}
		left.Store(writes)
		silent := &Store{pool: pool}
		dying, stop := context.WithTimeout(ctx, 200*time.Millisecond)
		go func() { _, _ = silent.NextRun(dying, store.Worker{Owner: "silent", Lease: time.Minute}) }()
		time.Sleep(100 * time.Millisecond)
		healthy, end := context.WithTimeout(ctx, 2*time.Second)
		if _, err := good.NextRun(healthy, store.Worker{Owner: "healthy", Lease: time.Minute}); healthy.Err() != nil {
			t.Fatalf("after %d writes of the silent process: %v", writes, err)
		}
		end()
		stop()
		for range len(conns) {
			_ = (<-conns).Close()
		}
	}
}

func TestPg_QueueMigrationNamesUnfinishedRuns(t *testing.T) {
	ctx := context.Background()
	s, err := New(ctx, os.Getenv("AGENT_LOOP_PG_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	sid, err := s.CreateSession(ctx, store.Session{TenantID: core.DefaultTenant, CreatedBy: core.DefaultPrincipal})
	if err != nil {
		t.Fatal(err)
	}
	want := map[core.RunID]string{}
	for workflow, name := range map[string]string{`{"name":"w"}`: "w", `{"name":"w","x":"\u0000"}`: "", `{}`: "", "": ""} {
		id, err := s.CreateRun(ctx, store.Run{TenantID: core.DefaultTenant, SessionID: sid, Status: core.RunPaused, Workflow: []byte(workflow)})
		if err != nil {
			t.Fatal(err)
		}
		want[id] = name
	}
	if _, err := s.pool.Exec(ctx, `ALTER TABLE runs DROP COLUMN workflow_name`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, `DELETE FROM schema_migrations WHERE version >= 14`); err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for id, name := range want {
		var got string
		if err := s.pool.QueryRow(ctx, `SELECT workflow_name FROM runs WHERE run_id=$1`, string(id)).Scan(&got); err != nil || got != name {
			t.Errorf("got %q, want %q: %v", got, name, err)
		}
	}
}
