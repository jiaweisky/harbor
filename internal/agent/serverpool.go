package agent

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// ErrNoServer reports that a pool at capacity has no idle server to evict. It is
// only reachable when more distinct workdirs need a server at once than the pool
// may hold, which the turn limiter prevents; it is an error rather than a block
// so a misconfiguration surfaces instead of deadlocking.
var ErrNoServer = errors.New("agent: no server available")

// PoolConfig describes how a ServerPool starts, checks, and stops servers.
type PoolConfig struct {
	// Capacity bounds how many servers may exist at once. A pool of one is the
	// ordinary case (a single server for a single workdir); capacity <= 0 means
	// unbounded.
	Capacity int
	// Spawn starts a server in dir and returns its base URL.
	Spawn func(ctx context.Context, dir string) (string, error)
	// Probe reports whether the server behind base still answers. When nil the
	// cached server is trusted.
	Probe func(ctx context.Context, base string) bool
	// Stop terminates the server started in dir. It is called when a server is
	// found dead and replaced, or evicted to make room.
	Stop func(dir string)
}

// ServerPool keeps one long-running CLI server per working directory.
//
// A server-mode CLI that reads its working directory from the process rather
// than from the request (codebuddy: both session/new's cwd and the runs API's
// message body carry no usable directory) serves every turn in the directory it
// was started in. Sharing one server across contexts therefore voids worktree
// isolation: two worktrees would edit the same tree. Keying the server by the
// resolved workdir restores it, at the cost of one process per directory in use.
//
// Servers are reused, so a context's later turns find its directory's server
// warm. Because directories accumulate while processes must not, the pool evicts
// the least recently used server with no turn in flight once it is at capacity.
type ServerPool struct {
	cfg PoolConfig

	mu      sync.Mutex
	servers map[string]*pooledServer
}

// pooledServer is one directory's server. leases counts the turns currently
// using it, so it is never evicted underneath one.
type pooledServer struct {
	base   string
	leases int
	used   time.Time
}

// NewServerPool builds a pool. A nil or already-empty Spawn panics at first use
// rather than silently serving nothing.
func NewServerPool(cfg PoolConfig) *ServerPool {
	return &ServerPool{cfg: cfg, servers: map[string]*pooledServer{}}
}

// Acquire returns the base URL of the server for dir, starting one if the
// directory has none, and a release function the caller must invoke when its
// turn ends. release is idempotent.
func (p *ServerPool) Acquire(ctx context.Context, dir string) (base string, release func(), err error) {
	base, err = p.lease(ctx, dir)
	if err != nil {
		return "", nil, err
	}

	var once sync.Once

	return base, func() {
		once.Do(func() { p.unlease(dir) })
	}, nil
}

// lease makes dir's server exist and records one turn against it, evicting an
// idle server first when the pool is full.
func (p *ServerPool) lease(ctx context.Context, dir string) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if s, ok := p.servers[dir]; ok {
		if p.cfg.Probe == nil || p.cfg.Probe(ctx, s.base) {
			s.leases++
			s.used = time.Now()

			return s.base, nil
		}

		// The server died: replace it rather than failing every later turn.
		p.drop(dir)
	}

	if err := p.makeRoom(); err != nil {
		return "", err
	}

	if p.cfg.Spawn == nil {
		return "", errors.New("agent: server pool has no spawn function")
	}

	base, err := p.cfg.Spawn(ctx, dir)
	if err != nil {
		return "", err
	}

	p.servers[dir] = &pooledServer{base: base, leases: 1, used: time.Now()}

	return base, nil
}

// unlease records that a turn finished with dir's server.
func (p *ServerPool) unlease(dir string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if s, ok := p.servers[dir]; ok {
		s.leases--
		s.used = time.Now()
	}
}

// makeRoom evicts the least recently used idle server when the pool is at
// capacity. It is called with the lock held.
func (p *ServerPool) makeRoom() error {
	if p.cfg.Capacity <= 0 || len(p.servers) < p.cfg.Capacity {
		return nil
	}

	oldest := ""
	var oldestAt time.Time

	for dir, s := range p.servers {
		if s.leases > 0 {
			continue
		}

		if oldest == "" || s.used.Before(oldestAt) {
			oldest, oldestAt = dir, s.used
		}
	}

	if oldest == "" {
		return fmt.Errorf("%w: all %d servers are in use", ErrNoServer, len(p.servers))
	}

	p.drop(oldest)

	return nil
}

// drop removes dir's entry and stops its process. Called with the lock held.
func (p *ServerPool) drop(dir string) {
	delete(p.servers, dir)

	if p.cfg.Stop != nil {
		p.cfg.Stop(dir)
	}
}

// Len reports how many servers the pool holds, for tests and diagnostics.
func (p *ServerPool) Len() int {
	p.mu.Lock()
	defer p.mu.Unlock()

	return len(p.servers)
}
