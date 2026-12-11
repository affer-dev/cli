package mcp

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestClientCloseCancelsInFlightConnectAll(t *testing.T) {
	oldConnect := connectServer
	t.Cleanup(func() { connectServer = oldConnect })

	started := make(chan struct{}, 1)
	observedErr := make(chan error, 1)
	connectServer = func(ctx context.Context, cfg ServerConfig) (*Conn, error) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-ctx.Done()
		observedErr <- ctx.Err()
		return nil, ctx.Err()
	}

	c := NewClient()
	done := make(chan map[string]error, 1)
	go func() {
		done <- c.ConnectAll(context.Background(), []ServerConfig{{Name: "hanging"}}, 5*time.Second)
	}()

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for ConnectAll to invoke connectServer")
	}

	closeStart := time.Now()
	_ = c.Close()

	select {
	case errs := <-done:
		elapsed := time.Since(closeStart)
		if elapsed >= 500*time.Millisecond {
			t.Fatalf("ConnectAll took %v after Client.Close(), want <500ms", elapsed)
		}
		if !errors.Is(errs["hanging"], context.Canceled) {
			t.Fatalf("ConnectAll err = %v, want context.Canceled", errs["hanging"])
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ConnectAll did not return promptly after Client.Close()")
	}

	select {
	case err := <-observedErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("connectServer ctx.Err() = %v, want context.Canceled", err)
		}
	default:
		t.Fatal("connectServer did not observe cancellation")
	}

	if got := c.Conn("hanging"); got != nil {
		t.Fatalf("Client leaked connection after Close(): %v", got)
	}
}

func TestClientCloseCancelsInFlightReconnectServer(t *testing.T) {
	oldConnect := connectServer
	t.Cleanup(func() { connectServer = oldConnect })

	started := make(chan struct{}, 1)
	observedErr := make(chan error, 1)
	connectServer = func(ctx context.Context, cfg ServerConfig) (*Conn, error) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-ctx.Done()
		observedErr <- ctx.Err()
		return nil, ctx.Err()
	}

	c := NewClient()
	c.mu.Lock()
	c.cfgs["flaky"] = ServerConfig{Name: "flaky"}
	c.initBudget = 5 * time.Second
	c.mu.Unlock()

	type res struct {
		conn *Conn
		err  error
	}
	done := make(chan res, 1)
	go func() {
		conn, err := c.reconnectServer(context.Background(), "flaky", nil)
		done <- res{conn: conn, err: err}
	}()

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for reconnectServer to invoke connectServer")
	}

	closeStart := time.Now()
	_ = c.Close()

	select {
	case r := <-done:
		elapsed := time.Since(closeStart)
		if elapsed >= 500*time.Millisecond {
			t.Fatalf("reconnectServer took %v after Client.Close(), want <500ms", elapsed)
		}
		if r.conn != nil || !errors.Is(r.err, context.Canceled) {
			t.Fatalf("reconnectServer = (%v, %v), want (nil, context.Canceled)", r.conn, r.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("reconnectServer did not return promptly after Client.Close()")
	}

	select {
	case err := <-observedErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("connectServer ctx.Err() = %v, want context.Canceled", err)
		}
	default:
		t.Fatal("connectServer did not observe cancellation")
	}

	if got := c.Conn("flaky"); got != nil {
		t.Fatalf("Client leaked connection after Close(): %v", got)
	}
}

func TestClientCloseClosesConnectionsConcurrently(t *testing.T) {
	oldClose := closeMCPConn
	t.Cleanup(func() { closeMCPConn = oldClose })

	const numConns = 3
	var entered atomic.Int32
	allEntered := make(chan struct{})
	wantErr := errors.New("mcp server close failed")

	closeMCPConn = func(conn *Conn) error {
		if entered.Add(1) == numConns {
			close(allEntered)
		}
		select {
		case <-allEntered:
		case <-time.After(time.Second):
			return errors.New("timed out waiting for concurrent close (closes ran sequentially)")
		}
		if conn.cfg.Name == "srv2" {
			return wantErr
		}
		return nil
	}

	c := NewClient()
	c.mu.Lock()
	c.conns["srv1"] = &Conn{cfg: ServerConfig{Name: "srv1"}}
	c.conns["srv2"] = &Conn{cfg: ServerConfig{Name: "srv2"}}
	c.conns["srv3"] = &Conn{cfg: ServerConfig{Name: "srv3"}}
	c.mu.Unlock()

	errs := c.Close()
	if len(errs) != 1 || !errors.Is(errs["srv2"], wantErr) {
		t.Fatalf("Close() errors = %v, want only srv2=%v", errs, wantErr)
	}
}
