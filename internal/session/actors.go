package session

import (
	"sync"
	"time"
)

// Defaults of the bounded actor registry.
const (
	DefaultMailbox   = 16
	DefaultIdle      = 5 * time.Minute
	DefaultMaxActors = 1024
)

type actor struct {
	key      string
	box      chan func()
	stop     chan struct{}
	lastUsed time.Time
	running  bool
}

// Actors runs jobs serially per key, each key on its own goroutine with a
// bounded mailbox and a hard cap on active actors. When at capacity, Submit
// evicts the least-recently-used idle actor; if all actors are busy, Submit
// returns false so goroutine count never grows unbounded.
type Actors struct {
	mailbox   int
	idle      time.Duration
	maxActors int
	now       func() time.Time

	mu     sync.Mutex
	actors map[string]*actor
	closed bool
	quit   chan struct{}
	wg     sync.WaitGroup
}

// NewActors returns a bounded actor set with DefaultMaxActors.
func NewActors(mailbox int, idle time.Duration) *Actors {
	return NewActorsWithCap(mailbox, DefaultMaxActors, idle)
}

// NewActorsWithCap returns a bounded actor set. Values <= 0 take defaults.
func NewActorsWithCap(mailbox, maxActors int, idle time.Duration) *Actors {
	if mailbox <= 0 {
		mailbox = DefaultMailbox
	}
	if maxActors <= 0 {
		maxActors = DefaultMaxActors
	}
	if idle <= 0 {
		idle = DefaultIdle
	}
	return &Actors{
		mailbox:   mailbox,
		idle:      idle,
		maxActors: maxActors,
		now:       time.Now,
		actors:    make(map[string]*actor),
		quit:      make(chan struct{}),
	}
}

// Submit queues job on the actor of key, starting it if needed. It never
// blocks: false means the mailbox is full, the registry is at capacity with
// all actors busy, or the registry is closed.
func (a *Actors) Submit(key string, job func()) bool {
	if job == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return false
	}
	now := a.now()
	act := a.actors[key]
	if act == nil {
		if len(a.actors) >= a.maxActors {
			if !a.evictIdleLocked() {
				return false
			}
		}
		act = &actor{
			key:      key,
			box:      make(chan func(), a.mailbox),
			stop:     make(chan struct{}),
			lastUsed: now,
		}
		a.actors[key] = act
		a.wg.Add(1)
		go a.run(act)
	}
	select {
	case act.box <- job:
		act.lastUsed = now
		return true
	default:
		return false
	}
}

// evictIdleLocked removes and signals the least-recently-used idle actor.
// Caller must hold a.mu.
func (a *Actors) evictIdleLocked() bool {
	var victim *actor
	for _, cand := range a.actors {
		if cand.running || len(cand.box) > 0 {
			continue
		}
		if victim == nil || cand.lastUsed.Before(victim.lastUsed) {
			victim = cand
		}
	}
	if victim == nil {
		return false
	}
	delete(a.actors, victim.key)
	close(victim.stop)
	return true
}

// Active returns the number of live actors in the registry.
func (a *Actors) Active() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.actors)
}

// Close stops accepting jobs, drops queued ones, and returns a channel closed
// once all running jobs have finished. Dropped work must be recoverable from
// the database.
func (a *Actors) Close() <-chan struct{} {
	a.mu.Lock()
	if !a.closed {
		a.closed = true
		close(a.quit)
	}
	a.mu.Unlock()
	done := make(chan struct{})
	go func() {
		a.wg.Wait()
		close(done)
	}()
	return done
}

func (a *Actors) run(act *actor) {
	defer a.wg.Done()
	defer func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.actors[act.key] == act {
			delete(a.actors, act.key)
		}
	}()
	timer := time.NewTimer(a.idle)
	defer timer.Stop()
	for {
		select {
		case <-a.quit:
			return
		case <-act.stop:
			return
		default:
		}
		select {
		case <-a.quit:
			return
		case <-act.stop:
			return
		case job := <-act.box:
			a.mu.Lock()
			act.running = true
			a.mu.Unlock()

			func() {
				defer func() {
					a.mu.Lock()
					act.running = false
					act.lastUsed = a.now()
					a.mu.Unlock()
				}()
				job()
			}()

			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(a.idle)
		case <-timer.C:
			a.mu.Lock()
			if len(act.box) == 0 {
				if a.actors[act.key] == act {
					delete(a.actors, act.key)
				}
				a.mu.Unlock()
				return
			}
			a.mu.Unlock()
			timer.Reset(a.idle)
		}
	}
}
