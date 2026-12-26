package socketauthority

import "errors"

// A completion retains the result for concurrent close callers. Admission is
// stopped before any socket I/O or worker join starts.
type socketClosure struct {
	done chan struct{}
	err  error
}

func (c *socketClosure) wait() error {
	<-c.done
	return c.err
}

// startCloseLocked keeps closing paths in the capacity ledger until physical
// sockets have stopped. Acquire can wait on just this path.
func (a *Authority) startCloseLocked(entry *pathSockets) *socketClosure {
	if entry.closing != nil {
		return entry.closing
	}
	closing := &socketClosure{done: make(chan struct{})}
	entry.closing = closing
	go func() {
		err := entry.close()
		a.mu.Lock()
		if a.paths[entry.key] == entry {
			delete(a.paths, entry.key)
		}
		delete(a.entries, entry)
		a.udpCount -= len(entry.mux.endpoints)
		a.tcpCount -= entry.tcpCount()
		// Credit only physically closed sockets, before another waiter
		// can take them. Surplus and canceled transfers return to the pool.
		if next := entry.successor; next != nil && !next.settled {
			moved := min(next.pendingUDP, len(entry.mux.endpoints))
			next.pendingUDP -= moved
			next.udpSlots += moved
			a.udpReserved += moved
		}
		entry.successor = nil
		a.notifyLocked()
		closing.err = err
		close(closing.done)
		a.mu.Unlock()
	}()
	return closing
}

func (a *Authority) Close() error {
	a.mu.Lock()
	if a.closing != nil {
		closing := a.closing
		a.mu.Unlock()
		return closing.wait()
	}
	closing := &socketClosure{done: make(chan struct{})}
	a.closing = closing
	a.notifyLocked()
	paths := make([]*socketClosure, 0, len(a.entries))
	for entry := range a.entries {
		paths = append(paths, a.startCloseLocked(entry))
	}
	a.mu.Unlock()
	var err error
	for _, path := range paths {
		err = errors.Join(err, path.wait())
	}
	closing.err = err
	close(closing.done)
	return err
}

func (l *Lease) Close() error {
	if l == nil {
		return nil
	}
	a := l.authority
	a.mu.Lock()
	if !l.released {
		l.released = true
		l.entry.refs--
		if l.entry.refs == 0 {
			a.startCloseLocked(l.entry)
		}
	}
	closing := l.entry.closing
	a.mu.Unlock()
	if closing != nil {
		return closing.wait()
	}
	return nil
}
