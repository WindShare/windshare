package sessioncore

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/content/records"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/session/requestlane"
	"github.com/windshare/windshare/core/transfer"
	"github.com/windshare/windshare/core/transfer/lanes"
)

type deliveryWorkloads struct {
	FragmentBytes, FramingBytes, BlockBytes int
	FileConcurrency, CommitMs               int
	Folders                                 []struct {
		Name              string
		Paths             []deliveryPath
		FileBytes         []int
		FileStepBytes     int
		Repeat, MaxMs     int
		MaxQueueMs        int
		MaxRedundantBytes *int
	}
	Streams []struct {
		Name                                             string
		Paths                                            []deliveryPath
		Blocks, MaxMs, MaxRedundantBytes, PriorFileBytes int
	}
}

type deliveryPath struct {
	Route           string
	RTTMs, KiBps    int
	AfterFirstKiBps *int
}

func (p deliveryPath) rtt() time.Duration { return time.Duration(p.RTTMs) * time.Millisecond }

type timedLane struct {
	path      deliveryPath
	workload  *deliveryWorkloads
	mu        sync.Mutex
	freeAt    time.Time
	peakQueue time.Duration
	received  atomic.Int64
}

type timedFragment struct {
	due   time.Time
	bytes int
}

func (link *timedLane) reserve(left int) []timedFragment {
	// Request latency overlaps, but a physical lane has only one payload budget.
	// Reserve the FIFO interval before waiting so later requests cannot overtake it.
	link.mu.Lock()
	defer link.mu.Unlock()
	ready := time.Now().Add(link.path.rtt())
	link.peakQueue = max(link.peakQueue, link.freeAt.Sub(ready))
	if ready.After(link.freeAt) {
		link.freeAt = ready
	}
	var fragments []timedFragment
	rate := link.path.KiBps
	for left > 0 && rate > 0 {
		bytes := min(left, link.workload.FragmentBytes)
		link.freeAt = link.freeAt.Add(time.Second * time.Duration(bytes) / time.Duration(rate*1024))
		fragments = append(fragments, timedFragment{due: link.freeAt, bytes: bytes})
		left -= bytes
		if link.path.AfterFirstKiBps != nil {
			rate = *link.path.AfterFirstKiBps
		}
	}
	return fragments
}

func (link *timedLane) FetchBlock(ctx context.Context, demand lanes.Demand, receive func(uint64)) (records.BlockRecord, error) {
	size, err := demand.Descriptor.Geometry().BlockPlainLength(demand.Index)
	if err != nil {
		return records.BlockRecord{}, err
	}
	left := int(size) + link.workload.FramingBytes
	for _, fragment := range link.reserve(left) {
		select {
		case <-ctx.Done():
			return records.BlockRecord{}, ctx.Err()
		case <-time.After(time.Until(fragment.due)):
			link.received.Add(int64(fragment.bytes))
			receive(uint64(fragment.bytes))
			left -= fragment.bytes
		}
	}
	if left > 0 {
		// A stalled transport stays live until the winner or deadline cancels it.
		<-ctx.Done()
		return records.BlockRecord{}, ctx.Err()
	}
	return records.NewBlockRecord(demand.Descriptor, demand.Index, make([]byte, size))
}

type deliveryReplay struct {
	runtime     *Runtime
	broker      *transfer.BlockBroker
	links       []*timedLane
	workload    *deliveryWorkloads
	usefulBytes atomic.Int64
}

func newDeliveryReplay(t *testing.T, w *deliveryWorkloads, paths []deliveryPath) *deliveryReplay {
	t.Helper()
	runtime, _ := newUnstartedRuntime(t, protocolsession.RoleReceiver)
	set, err := lanes.New(lanes.Config{ProtocolSessionID: runtime.ProtocolSessionID()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(set.Close)
	runtime.ConfigureLanes(func(id session.LaneIdentity) time.Duration {
		return set.EstimateQueuedContent(lanes.Identity(id))
	}, nil)
	replay := &deliveryReplay{runtime: runtime, workload: w}
	for i, path := range paths {
		id := runtime.initial
		if i > 0 {
			id = session.LaneIdentity{ID: uint32(i + 1), Epoch: 1}
			channel, peer := newMemoryChannelPair()
			t.Cleanup(func() { _ = peer.Close() })
			if _, err := runtime.lanes.add(id, channel, permissiveInboundAuthenticator(), false); err != nil {
				t.Fatal(err)
			}
		}
		// Native connections arrive with a measured handshake round trip.
		runtime.lanes.active[id.ID].requests = requestlane.New(path.rtt())
		link := &timedLane{path: path, workload: w}
		replay.links = append(replay.links, link)
		route := map[string]lanes.Route{"direct": lanes.RouteDirect, "application-relay": lanes.RouteRelay}[path.Route]
		if err := set.Add(lanes.Identity(id), route, link); err != nil {
			t.Fatal(err)
		}
	}
	budget, err := transfer.NewPlaintextBudget(transfer.DefaultProcessPlaintextBytes)
	if err != nil {
		t.Fatal(err)
	}
	replay.broker, err = transfer.NewBlockBroker(transfer.BlockBrokerConfig{
		ShareInstance: runtime.ShareInstance(), Blocks: set, ProcessBudget: budget,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := replay.broker.Close(); err != nil {
			t.Error(err)
		}
	})
	return replay
}

func (r *deliveryReplay) control(kind protocolsession.MessageKind) error {
	selected, reservation, _, err := r.runtime.lanes.selectRequestLane(nil, kind)
	if err != nil {
		return err
	}
	rtt := r.links[selected.identity.ID-1].path.rtt()
	if kind == protocolsession.MessageReleaseLease {
		// Lease retirement competes for control capacity without delaying publication.
		time.AfterFunc(rtt, func() { reservation.Complete(time.Now()) })
	} else {
		time.Sleep(rtt)
		reservation.Complete(time.Now())
	}
	return nil
}

func (r *deliveryReplay) read(ctx context.Context, index, size int) error {
	geometry, err := content.NewFileGeometry(uint64(size), uint32(r.workload.BlockBytes))
	if err != nil {
		return err
	}
	// Count one framed copy per requested block, independent of competing attempts.
	r.usefulBytes.Add(int64(size) + int64(geometry.BlockCount())*int64(r.workload.FramingBytes))
	var id catalog.FileID
	binary.LittleEndian.PutUint64(id[:], uint64(index+1))
	descriptor, err := content.NewFileRevisionDescriptor(r.runtime.ShareInstance(), id, content.FileRevision(id), geometry, catalog.ModifiedTime{})
	if err != nil {
		return err
	}
	var written int
	err = r.broker.ReadRange(ctx, content.LeaseID(id), descriptor, content.Range{End: uint64(size)},
		transfer.RangeSinkFunc(func(_ context.Context, _ uint64, data content.Plaintext) error {
			written += data.Len()
			return nil
		}))
	if err == nil && written != size {
		return fmt.Errorf("file %d: received %d of %d bytes", index, written, size)
	}
	return err
}

func (r *deliveryReplay) folderFile(ctx context.Context, index, size int) error {
	if err := r.control(protocolsession.MessageOpenRevisions); err != nil {
		return err
	}
	if err := r.read(ctx, index, size); err != nil {
		return err
	}
	if err := r.control(protocolsession.MessageReleaseLease); err != nil {
		return err
	}
	time.Sleep(time.Duration(r.workload.CommitMs) * time.Millisecond)
	return nil
}

func replayFiles(t *testing.T, count, parallel int, fetch func(int) error) {
	t.Helper()
	if count < 1 || parallel < 1 {
		t.Fatal("empty delivery batch")
	}
	var next atomic.Int64
	var workers sync.WaitGroup
	for range min(count, parallel) {
		workers.Go(func() {
			for {
				index := int(next.Add(1) - 1)
				if index >= count {
					return
				}
				if err := fetch(index); err != nil {
					t.Errorf("file %d: %v", index, err)
					return
				}
			}
		})
		// Break ties at startup without changing any millisecond-scale measurements.
		synctest.Sleep(time.Nanosecond)
	}
	workers.Wait()
}

func (r *deliveryReplay) checkRedundantBytes(t *testing.T, limit int) {
	t.Helper()
	var received int64
	for _, link := range r.links {
		received += link.received.Load()
	}
	redundant := received - r.usefulBytes.Load()
	t.Logf("redundant bytes %d", redundant)
	if redundant < 0 || redundant > int64(limit) {
		t.Errorf("redundant bytes %d, limit %d", redundant, limit)
	}
}

func TestDeliveryWorkloads(t *testing.T) {
	var w deliveryWorkloads
	data, err := os.ReadFile("../../../../testdata/transfer/delivery-workloads.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &w); err != nil {
		t.Fatal(err)
	}
	if len(w.Folders) == 0 || len(w.Streams) == 0 || w.FileConcurrency < 1 || w.FragmentBytes < 1 || w.BlockBytes != catalog.DefaultChunkSize {
		t.Fatal("missing workloads or invalid transfer geometry")
	}
	for _, f := range w.Folders {
		t.Run(f.Name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newDeliveryReplay(t, &w, f.Paths)
				limit := time.Duration(f.MaxMs) * time.Millisecond
				ctx, cancel := context.WithTimeout(t.Context(), limit)
				defer cancel()
				start := time.Now()
				replayFiles(t, len(f.FileBytes)*f.Repeat, w.FileConcurrency, func(index int) error {
					size := f.FileBytes[index%len(f.FileBytes)] + index*f.FileStepBytes
					return r.folderFile(ctx, index, size)
				})
				t.Logf("elapsed %v", time.Since(start))
				if elapsed := time.Since(start); elapsed > limit {
					t.Errorf("batch took %v, limit %v", elapsed, limit)
				}
				synctest.Wait()
				if f.MaxRedundantBytes != nil {
					r.checkRedundantBytes(t, *f.MaxRedundantBytes)
				}
				for i, link := range r.links {
					if bound := time.Duration(f.MaxQueueMs) * time.Millisecond; bound > 0 && link.peakQueue > bound {
						t.Errorf("lane %d payload waited %v behind other transfers, limit %v", i+1, link.peakQueue, bound)
					}
				}
			})
		})
	}
	for _, s := range w.Streams {
		t.Run(s.Name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newDeliveryReplay(t, &w, s.Paths)
				limit := time.Duration(s.MaxMs) * time.Millisecond
				ctx, cancel := context.WithTimeout(t.Context(), limit)
				defer cancel()
				start := time.Now()
				if s.PriorFileBytes != 0 {
					// Trickle recovery needs a known alternative. A silent path can use a cold one.
					replayFiles(t, len(r.links), len(r.links), func(index int) error {
						return r.read(ctx, index+1, s.PriorFileBytes)
					})
				}
				if err := r.read(ctx, 0, s.Blocks*w.BlockBytes); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				t.Logf("elapsed %v", time.Since(start))
				r.checkRedundantBytes(t, s.MaxRedundantBytes)
				for _, link := range r.links {
					if link.path.AfterFirstKiBps != nil && link.received.Load() < int64(w.FragmentBytes) {
						t.Error("transfer never encountered impaired path")
					}
				}
			})
		})
	}
}
