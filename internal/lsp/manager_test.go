package lsp

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
)

func newMockLiveConn(name string) *Conn {
	return &Conn{
		cfg:         ServerConfig{Name: name},
		pending:     map[int64]chan rpcResult{},
		openedUris:  map[string]bool{},
		docVersions: map[string]int{},
		diagByID:    map[string]map[string][]Diagnostic{},
		closedCh:    make(chan struct{}),
	}
}

func TestManagerCloseRacingWithEnsureAliveDoesNotLeak(t *testing.T) {
	origStart := startServerWithRoot
	t.Cleanup(func() { startServerWithRoot = origStart })

	startedCh := make(chan struct{}, 1)
	releaseCh := make(chan struct{})
	var created []*Conn
	var createdMu sync.Mutex

	startServerWithRoot = func(ctx context.Context, cfg ServerConfig, root string) (*Conn, error) {
		c := newMockLiveConn(cfg.Name)
		createdMu.Lock()
		created = append(created, c)
		createdMu.Unlock()
		select {
		case startedCh <- struct{}{}:
		default:
		}
		<-releaseCh
		return c, nil
	}

	m := NewManager(t.TempDir())
	dead := newMockLiveConn("gopls")
	_ = dead.Close()
	m.mu.Lock()
	m.cfgs["gopls"] = ServerConfig{Name: "gopls", Command: "fake"}
	m.conns["gopls"] = dead
	m.mu.Unlock()

	var wg sync.WaitGroup
	wg.Add(1)
	var gotConn *Conn
	go func() {
		defer wg.Done()
		gotConn, _ = m.ensureAlive("gopls", dead)
	}()

	// Wait until StartWithRoot is in flight, then Close() the manager.
	<-startedCh
	m.Close()
	close(releaseCh)
	wg.Wait()

	if gotConn != nil {
		t.Fatalf("ensureAlive after Close returned non-nil conn: %+v", gotConn)
	}
	if len(m.Conns()) != 0 {
		t.Fatalf("manager still holds %d conns after Close", len(m.Conns()))
	}
	createdMu.Lock()
	defer createdMu.Unlock()
	if len(created) != 1 {
		t.Fatalf("expected 1 started conn, got %d", len(created))
	}
	if created[0].Alive() {
		t.Fatal("in-flight started conn was not closed after racing with Manager.Close")
	}

	// Subsequent liveConns must not respawn servers after Close.
	live, _ := m.liveConns()
	if len(live) != 0 {
		t.Fatalf("liveConns after Close returned %d conns, want 0", len(live))
	}
}

func TestManagerConcurrentEnsureAliveSingleRestart(t *testing.T) {
	origStart := startServerWithRoot
	t.Cleanup(func() { startServerWithRoot = origStart })

	var starts atomic.Int32
	var created []*Conn
	var createdMu sync.Mutex
	startServerWithRoot = func(ctx context.Context, cfg ServerConfig, root string) (*Conn, error) {
		starts.Add(1)
		c := newMockLiveConn(cfg.Name)
		createdMu.Lock()
		created = append(created, c)
		createdMu.Unlock()
		return c, nil
	}

	m := NewManager(t.TempDir())
	dead := newMockLiveConn("gopls")
	_ = dead.Close()
	m.mu.Lock()
	m.cfgs["gopls"] = ServerConfig{Name: "gopls", Command: "fake"}
	m.conns["gopls"] = dead
	m.mu.Unlock()

	const callers = 8
	results := make([]*Conn, callers)
	var wg sync.WaitGroup
	wg.Add(callers)
	for i := 0; i < callers; i++ {
		go func(idx int) {
			defer wg.Done()
			c, _ := m.ensureAlive("gopls", dead)
			results[idx] = c
		}(i)
	}
	wg.Wait()
	defer m.Close()

	if got := starts.Load(); got != 1 {
		t.Fatalf("concurrent ensureAlive triggered %d restarts, want 1", got)
	}
	live := m.Conn("gopls")
	if live == nil || !live.Alive() {
		t.Fatal("expected single live connection after concurrent ensureAlive")
	}
	for i, c := range results {
		if c != live {
			t.Fatalf("caller %d got different conn %p, want %p", i, c, live)
		}
	}
}

func TestXMLEscape(t *testing.T) {
	in := `a & b <c> "d"`
	want := `a &amp; b &lt;c&gt; &quot;d&quot;`
	if got := xmlEscape(in); got != want {
		t.Fatalf("xmlEscape(%q) = %q, want %q", in, got, want)
	}
}
