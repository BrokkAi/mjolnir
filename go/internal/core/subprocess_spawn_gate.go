package core

import (
	"errors"
	"sync"
)

// spawnGate decides which process starts a Windows worker admits while it
// quiesces its checkout. The decision is short and taken under mu; the start
// itself runs outside it, so a start that waits (one whose working directory
// is on a share that does not answer waits about 21 seconds) holds up neither
// other starts nor the refusal of later ones (#2618).
//
// The checkout drain needs more than a closed admission: a process an
// admitted start creates must not appear after the drain's last snapshot. So
// seal and pause return only once every admitted start has returned. Lives
// in a portable file so the race detector checks it on Linux.
type spawnGate struct {
	mu     sync.Mutex
	sealed bool
	// admitted counts starts that passed the decision and have not returned.
	// Add runs under mu while admission is open, so it never races a Wait.
	admitted sync.WaitGroup
}

func (g *spawnGate) start(start func() error) error {
	g.mu.Lock()
	if g.sealed {
		g.mu.Unlock()
		return errors.New("worker is quiescing its checkout")
	}
	g.admitted.Add(1)
	g.mu.Unlock()
	defer g.admitted.Done()
	return start()
}

// seal refuses every later start and returns once the admitted ones have.
func (g *spawnGate) seal() {
	g.mu.Lock()
	g.sealed = true
	g.mu.Unlock()
	g.admitted.Wait()
}

// pause holds later starts until resume and returns once the admitted ones
// have.
func (g *spawnGate) pause() (resume func()) {
	g.mu.Lock()
	g.admitted.Wait()
	return g.mu.Unlock
}
