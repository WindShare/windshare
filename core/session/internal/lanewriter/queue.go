package lanewriter

import (
	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/session/protocolsession"
)

type writeClass uint8

const (
	writeClassControl writeClass = iota
	writeClassData
	writeClassTerminal
)

type controlPriority uint8

const (
	controlPriorityUrgent controlPriority = iota
	controlPriorityNormal
	controlPriorityBackground
	controlPriorityCount
)

// Urgent headroom is reserved for small lane-admission and path/TURN controls
// so an already-open P2P lane can attach without queuing behind regular traffic.
// peer_offer and peer_answer stay in normal behind lane_attach (larger SDP
// payloads initiating a speculative attempt) while remaining ahead of trickle
// peer_candidate bursts and shielded by hasPendingPeerHandshake.
func classifyControlPriority(kind protocolsession.MessageKind) controlPriority {
	switch kind {
	case protocolsession.MessageLaneAttach,
		protocolsession.MessagePeerPathControl,
		protocolsession.MessageTURNControl:
		return controlPriorityUrgent
	case protocolsession.MessagePeerCandidate:
		return controlPriorityBackground
	default:
		return controlPriorityNormal
	}
}

type writePhase uint8

const (
	writeQueued writePhase = iota
	writeInFlight
	writeDone
)

type writeEntry struct {
	class       writeClass
	kind        protocolsession.MessageKind
	message     protocolsession.Message
	frameSize   int
	onDone      func(deliveredOrUncertain bool)
	done        chan struct{}
	phase       writePhase
	disposition framechannel.SendDisposition
	err         error
}

type laneQueueUsage struct {
	frames int
	bytes  int
}

// writeQueue holds the priority-tiered outbound queues and burst-fairness
// counters for a single Writer. All methods require the owning Writer.mu lock.
type writeQueue struct {
	terminal           *writeEntry
	control            [controlPriorityCount][]*writeEntry
	data               []*writeEntry
	controlUsage       [controlPriorityCount]laneQueueUsage
	dataUsage          laneQueueUsage
	controlBurst       int
	urgentControlBurst int
	normalControlBurst int
}

func (q *writeQueue) admit(entry *writeEntry) error {
	if entry.class == writeClassData {
		if q.dataUsage.frames >= protocolsession.DataQueueFrameLimit ||
			entry.frameSize > protocolsession.DataQueueByteLimit-q.dataUsage.bytes {
			return protocolsession.MarkNotSent(protocolsession.ErrDataQueueFull)
		}
		q.dataUsage.frames++
		q.dataUsage.bytes += entry.frameSize
		q.data = append(q.data, entry)
		return nil
	}
	tier := classifyControlPriority(entry.kind)
	if !q.canAdmitControl(tier, entry.frameSize) {
		return protocolsession.MarkNotSent(protocolsession.ErrControlQueueFull)
	}
	q.controlUsage[tier].frames++
	q.controlUsage[tier].bytes += entry.frameSize
	q.control[tier] = append(q.control[tier], entry)
	return nil
}

func (q *writeQueue) canAdmitControl(tier controlPriority, frameSize int) bool {
	// Urgent controls own dedicated headroom so regular/background congestion
	// can never reject lane admission or path maintenance. Background controls
	// stay sub-capped within the regular pool so trickle candidates cannot fill
	// all normal request/response slots.
	if tier == controlPriorityUrgent {
		urgent := q.controlUsage[controlPriorityUrgent]
		return urgent.frames < protocolsession.UrgentControlQueueFrameLimit &&
			frameSize <= protocolsession.UrgentControlQueueByteLimit-urgent.bytes
	}
	background := q.controlUsage[controlPriorityBackground]
	if tier == controlPriorityBackground &&
		(background.frames >= protocolsession.BackgroundControlQueueFrameLimit ||
			frameSize > protocolsession.BackgroundControlQueueByteLimit-background.bytes) {
		return false
	}
	normal := q.controlUsage[controlPriorityNormal]
	return normal.frames+background.frames < protocolsession.RegularControlQueueFrameLimit &&
		frameSize <= protocolsession.RegularControlQueueByteLimit-(normal.bytes+background.bytes)
}

func (q *writeQueue) withdraw(entry *writeEntry) {
	if entry.class == writeClassData {
		q.data = removeWriteEntry(q.data, entry)
		q.dataUsage.frames--
		q.dataUsage.bytes -= entry.frameSize
		if len(q.data) == 0 {
			q.controlBurst = 0
			q.urgentControlBurst = 0
		}
		return
	}
	tier := classifyControlPriority(entry.kind)
	q.control[tier] = removeWriteEntry(q.control[tier], entry)
	q.controlUsage[tier].frames--
	q.controlUsage[tier].bytes -= entry.frameSize
	if tier == controlPriorityBackground && len(q.control[controlPriorityBackground]) == 0 {
		q.normalControlBurst = 0
	}
}

func (q *writeQueue) popNext() *writeEntry {
	if q.terminal != nil {
		entry := q.terminal
		q.terminal = nil
		entry.phase = writeInFlight
		return entry
	}
	// Urgent controls bypass lower-tier controlBurst accounting and never wait
	// behind multi-frame data bursts, yielding a single data frame only after
	// their own full burst while data is queued.
	if len(q.control[controlPriorityUrgent]) > 0 {
		if q.urgentControlBurst >= protocolsession.MaximumControlBurst {
			if entry := q.popData(); entry != nil {
				return entry
			}
		}
		return q.popControlTier(controlPriorityUrgent)
	}
	if q.controlBurst >= protocolsession.MaximumControlBurst {
		if entry := q.popData(); entry != nil {
			return entry
		}
	}
	// Bound consecutive normal control frames when trickle ICE candidates wait
	// so heavy block-request traffic cannot starve P2P recovery, while never
	// letting a candidate overtake a queued peer_offer or peer_answer.
	if q.normalControlBurst >= protocolsession.MaximumControlBurst &&
		len(q.control[controlPriorityBackground]) > 0 &&
		!hasPendingPeerHandshake(q.control[controlPriorityNormal]) {
		return q.popControlTier(controlPriorityBackground)
	}
	if entry := q.popControlTier(controlPriorityNormal); entry != nil {
		return entry
	}
	q.normalControlBurst = 0
	if entry := q.popControlTier(controlPriorityBackground); entry != nil {
		return entry
	}
	return q.popData()
}

func (q *writeQueue) popControlTier(tier controlPriority) *writeEntry {
	entry, queue := shiftWriteEntry(q.control[tier])
	if entry == nil {
		return nil
	}
	q.control[tier] = queue
	q.controlUsage[tier].frames--
	q.controlUsage[tier].bytes -= entry.frameSize
	// Only accumulate fairness debt while the lower-priority queue is actually
	// waiting so idle history never penalizes future controls.
	if len(q.data) > 0 {
		q.controlBurst++
		if tier == controlPriorityUrgent {
			q.urgentControlBurst++
		}
	} else {
		q.controlBurst = 0
		q.urgentControlBurst = 0
	}
	switch tier {
	case controlPriorityNormal:
		if len(q.control[controlPriorityBackground]) > 0 {
			q.normalControlBurst++
		} else {
			q.normalControlBurst = 0
		}
	case controlPriorityBackground:
		q.normalControlBurst = 0
	}
	entry.phase = writeInFlight
	return entry
}

func (q *writeQueue) popData() *writeEntry {
	entry, queue := shiftWriteEntry(q.data)
	if entry == nil {
		return nil
	}
	q.data = queue
	q.dataUsage.frames--
	q.dataUsage.bytes -= entry.frameSize
	q.controlBurst = 0
	q.urgentControlBurst = 0
	entry.phase = writeInFlight
	return entry
}

func (q *writeQueue) preemptForTerminal(entry *writeEntry, err error) []func(bool) {
	drainedControl := q.control
	drainedData := q.data
	q.resetNonTerminal()
	q.terminal = entry
	callbacks := make([]func(bool), 0, countControlEntries(drainedControl)+len(drainedData))
	callbacks = finishControlEntriesLocked(callbacks, drainedControl, 0, err)
	return finishEntriesLocked(callbacks, drainedData, 0, err)
}

func (q *writeQueue) drainAll(err error) []func(bool) {
	drainedControl := q.control
	drainedData := q.data
	drainedTerminal := q.terminal
	q.resetNonTerminal()
	q.terminal = nil
	callbacks := make([]func(bool), 0, countControlEntries(drainedControl)+len(drainedData)+1)
	callbacks = finishControlEntriesLocked(callbacks, drainedControl, 0, err)
	callbacks = finishEntriesLocked(callbacks, drainedData, 0, err)
	if drainedTerminal != nil {
		if fn := finishEntryLocked(drainedTerminal, 0, err); fn != nil {
			callbacks = append(callbacks, fn)
		}
	}
	return callbacks
}

func (q *writeQueue) resetNonTerminal() {
	q.control = [controlPriorityCount][]*writeEntry{}
	q.data = nil
	q.controlUsage = [controlPriorityCount]laneQueueUsage{}
	q.dataUsage = laneQueueUsage{}
	q.controlBurst = 0
	q.urgentControlBurst = 0
	q.normalControlBurst = 0
}

func prepareWriteEntry(
	class writeClass,
	message protocolsession.Message,
	onDone func(deliveredOrUncertain bool),
) (*writeEntry, error) {
	if !message.Valid() {
		return nil, protocolsession.ErrInvalidMessage
	}
	frameSize, err := protocolsession.EnvelopeFrameSize(message.PlaintextLen())
	if err != nil {
		return nil, err
	}
	return &writeEntry{
		class:     class,
		kind:      message.Kind(),
		message:   message,
		frameSize: frameSize,
		onDone:    onDone,
		done:      make(chan struct{}),
		phase:     writeQueued,
	}, nil
}

func hasPendingPeerHandshake(queue []*writeEntry) bool {
	for _, entry := range queue {
		if entry.kind == protocolsession.MessagePeerOffer || entry.kind == protocolsession.MessagePeerAnswer {
			return true
		}
	}
	return false
}

func shiftWriteEntry(queue []*writeEntry) (*writeEntry, []*writeEntry) {
	if len(queue) == 0 {
		return nil, nil
	}
	entry := queue[0]
	queue[0] = nil
	queue = queue[1:]
	if len(queue) == 0 {
		queue = nil
	}
	return entry, queue
}

func removeWriteEntry(queue []*writeEntry, target *writeEntry) []*writeEntry {
	for i, entry := range queue {
		if entry == target {
			copy(queue[i:], queue[i+1:])
			queue[len(queue)-1] = nil
			queue = queue[:len(queue)-1]
			if len(queue) == 0 {
				return nil
			}
			return queue
		}
	}
	return queue
}

func finishEntryLocked(
	entry *writeEntry,
	disposition framechannel.SendDisposition,
	err error,
) func(bool) {
	if entry.phase == writeDone {
		return nil
	}
	entry.phase = writeDone
	entry.disposition = disposition
	entry.err = err
	onDone := entry.onDone
	entry.onDone = nil
	close(entry.done)
	return onDone
}

func finishEntriesLocked(
	callbacks []func(bool),
	entries []*writeEntry,
	disposition framechannel.SendDisposition,
	err error,
) []func(bool) {
	for _, entry := range entries {
		if fn := finishEntryLocked(entry, disposition, err); fn != nil {
			callbacks = append(callbacks, fn)
		}
	}
	return callbacks
}

func countControlEntries(queues [controlPriorityCount][]*writeEntry) int {
	total := 0
	for _, queue := range queues {
		total += len(queue)
	}
	return total
}

func finishControlEntriesLocked(
	callbacks []func(bool),
	queues [controlPriorityCount][]*writeEntry,
	disposition framechannel.SendDisposition,
	err error,
) []func(bool) {
	for _, queue := range queues {
		callbacks = finishEntriesLocked(callbacks, queue, disposition, err)
	}
	return callbacks
}
