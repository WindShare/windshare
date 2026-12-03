package diagnostics

import (
	"encoding/json"
	"math"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRecordsDetachInputsAndPreserveSourceTimeAndScope(t *testing.T) {
	raw := []byte{1, 2, 3}
	nested := Fields{"identity": Identity(raw), "count": Uint(math.MaxUint64)}
	fields := Fields{"nested": Object(nested)}
	record := New("future.source.event", fields).At(time.Unix(123, 456)).Correlate(Fields{"session": Identity(raw)})
	nested["count"] = Uint(0)
	fields["nested"] = Text("mutated")
	raw[0] = 9
	stream, err := NewStream(4, func() time.Time { return time.Unix(999, 0) })
	if err != nil {
		t.Fatal(err)
	}
	original := stream.Sink()
	bound := original.Bind(Scope{EngineID: "a", TaskID: "a:1", Workflow: "share"})
	if !bound.Emit(record) || !original.Emit(record.With(Fields{"extra": Bool(true)})) {
		t.Fatal("record rejected")
	}
	completion := stream.Close()
	if completion.Enqueued != 2 || completion.CapacityDropped != 0 {
		t.Fatal(completion)
	}
	first, second := <-stream.Records(), <-stream.Records()
	if first.Scope().TaskID != "a:1" || second.Scope().TaskID != "" || first.ObservedAt() != record.ObservedAt() {
		t.Fatal("ownership or source time overwritten")
	}
	if first.Payload().Get("nested").Get("count").Uint() != math.MaxUint64 || first.Payload().Get("nested").Get("identity").Text() != "AQID" {
		t.Fatal("record aliases input")
	}
	if first.Payload().Get("extra").Present() || !second.Payload().Get("extra").Bool() || !second.Payload().Get("nested").Present() {
		t.Fatal("enrichment mutated source")
	}
	encoded, err := json.Marshal(first.Payload())
	if err != nil || !strings.Contains(string(encoded), "18446744073709551615") {
		t.Fatalf("64-bit counter lost: %s %v", encoded, err)
	}
}

type panicSource struct{}

func (panicSource) DiagnosticRecord() Record { panic("disabled diagnostics encoded source") }
func TestDisabledSinkSkipsEncoding(t *testing.T) {
	if (Sink{}).Record(panicSource{}) {
		t.Fatal("disabled sink accepted record")
	}
}

func TestUnconsumedStreamIsBoundedAndCloseJoinsConcurrentPublishers(t *testing.T) {
	stream, _ := NewStream(1, nil)
	sink := stream.Sink()
	const workers = 8
	const perWorker = 256
	var group sync.WaitGroup
	record := New("unrecognized", Fields{"data": Text("evidence")})
	for range workers {
		group.Go(func() {
			for range perWorker {
				sink.Emit(record)
			}
		})
	}
	group.Wait()
	sink.Lost("source_queue", 7)
	cut := stream.Close()
	if cut.Enqueued != 1 || cut.CapacityDropped != workers*perWorker-1+7+1 {
		t.Fatalf("loss accounting: %+v", cut)
	}
	if sink.Emit(record) {
		t.Fatal("publication after close")
	}
	if stream.Close() != cut {
		t.Fatal("completion was not stable")
	}
	got := <-stream.Records()
	if got.Name() != "unrecognized" {
		t.Fatal("unknown event filtered")
	}
	if _, open := <-stream.Records(); open {
		t.Fatal("stream not closed")
	}
}

func TestValuesRemainJSONAndBoundDiagnosticText(t *testing.T) {
	input := strings.Repeat("界", MaximumTextBytes)
	encoded, err := json.Marshal(Object(Fields{"large": Text(input), "empty": Array(), "nan": Number(math.NaN())}))
	if err != nil || !json.Valid(encoded) || len(encoded) > MaximumTextBytes+128 {
		t.Fatalf("invalid or unbounded record (%d bytes): %v", len(encoded), err)
	}
	if !strings.Contains(string(encoded), `"empty":[]`) {
		t.Fatalf("empty collection became null: %s", encoded)
	}
	arr := Array(Text("alpha"), Text("beta"))
	elems := arr.Elements()
	if len(elems) != 2 || elems[0].Text() != "alpha" || elems[1].Text() != "beta" {
		t.Fatalf("Elements() = %+v", elems)
	}
	elems[0] = Text("mutated")
	if arr.Elements()[0].Text() != "alpha" {
		t.Fatal("Elements() aliased backing array")
	}
}

func TestControlledSinkTogglesWithoutReenablingCapturedSinks(t *testing.T) {
	stream, err := NewStream(8, func() time.Time { return time.Unix(100, 0) })
	if err != nil {
		t.Fatal(err)
	}
	controlled, setEnabled := stream.Controlled(false)
	engineSink := controlled.Bind(Scope{EngineID: "engine-1"})
	if engineSink.Enabled() || engineSink.Record(panicSource{}) {
		t.Fatal("disabled controlled sink accepted a record")
	}

	captured, stopCapture := stream.Capture()
	setEnabled(true)
	if !engineSink.Emit(New("first", Fields{"step": Uint(1)})) {
		t.Fatal("enabled controlled sink dropped record")
	}
	if !captured.Emit(New("task", Fields{"step": Uint(2)})) {
		t.Fatal("active capture dropped record")
	}

	stopCapture()
	setEnabled(false)
	if engineSink.Enabled() || engineSink.Record(panicSource{}) || captured.Enabled() {
		t.Fatal("disabled sinks stayed active")
	}

	setEnabled(true)
	if captured.Enabled() {
		t.Fatal("revoked capture was reactivated")
	}
	if !engineSink.Emit(New("second", Fields{"step": Uint(3)})) {
		t.Fatal("re-enabled controlled sink dropped record")
	}

	cut := stream.Close()
	if cut.Enqueued != 3 || cut.CapacityDropped != 0 {
		t.Fatalf("completion = %+v", cut)
	}
	first, taskRec, second := <-stream.Records(), <-stream.Records(), <-stream.Records()
	if first.Name() != "first" || first.Scope() != (Scope{EngineID: "engine-1"}) ||
		taskRec.Name() != "task" ||
		second.Name() != "second" || second.Scope() != (Scope{EngineID: "engine-1"}) {
		t.Fatalf("records = %+v %+v %+v", first, taskRec, second)
	}
}
