package contentflow

import (
	"github.com/windshare/windshare/core/content/records"
	"github.com/windshare/windshare/core/session/protocolsession"
)

// AssemblyCapacity is one physical response, including its complete sealed
// object while authentication runs. Receipt alone cannot return these bytes.
type AssemblyCapacity struct {
	assembler   *Assembler
	reservation *reassemblyReservation
	operation   protocolsession.OperationID
	record      records.RecordID
	released    bool
}

func (a *Assembler) TryReserve(bytes uint64) (*AssemblyCapacity, <-chan struct{}, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return nil, nil, ErrAssemblerClosed
	}
	reservation, changed, err := tryReserveReassembly(a.hierarchy, bytes)
	if reservation == nil {
		return nil, changed, err
	}
	return &AssemblyCapacity{assembler: a, reservation: reservation}, nil, nil
}

func (capacity *AssemblyCapacity) AcceptAuthenticated(message protocolsession.Message) (AssemblyResult, error) {
	return capacity.assembler.acceptAuthenticated(message, capacity)
}

// The assembler lock serializes binding and release. One reservation covers
// exactly one response, even when its fragments arrive on different lanes.
func (capacity *AssemblyCapacity) bindLocked(fragment Fragment) error {
	if capacity.released {
		return ErrAssemblerClosed
	}
	if uint64(fragment.TotalLength) > capacity.reservation.bytes {
		return ErrReassemblyBudget
	}
	if capacity.operation.IsZero() {
		capacity.operation, capacity.record = fragment.OperationID, fragment.RecordID
	} else if capacity.operation != fragment.OperationID || capacity.record != fragment.RecordID {
		return ErrFragmentConflict
	}
	return nil
}

func (capacity *AssemblyCapacity) Release() {
	a := capacity.assembler
	a.mu.Lock()
	defer a.mu.Unlock()
	if capacity.released {
		return
	}
	capacity.released = true
	if !capacity.operation.IsZero() && !a.closed {
		a.retireOperationLocked(capacity.operation)
	}
	capacity.reservation.Release()
}
