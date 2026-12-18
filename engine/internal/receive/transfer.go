package receive

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/connectivity/v2peer/peerset"
	"github.com/windshare/windshare/connectivity/v2signal"
	"github.com/windshare/windshare/core/catalog"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/liveshare"
	"github.com/windshare/windshare/core/session/protocolsession"

	receiversession "github.com/windshare/windshare/core/session/receiversession"
	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	transferlanes "github.com/windshare/windshare/core/transfer/lanes"
	"github.com/windshare/windshare/core/transfer/ordinaryoutput"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine/output"
	"github.com/windshare/windshare/transport/relayv2"
)

var (
	errGetOutputOperationAlreadyRunning = errors.New("get output operation is already running")
	errGetOutputOperationNeedsAttention = errors.New("get output operation needs attention")
	errGetOutputOperationAmbiguous      = errors.New("get output operation ownership is ambiguous")
	ErrRetainedOutputMissing            = errors.New("no retained download matches this link and selection")
	errGetOutputReservationContract     = errors.New("get output operation reservation violated its contract")
)

type getOutputPreparation struct {
	scope        receivecontract.RecoveryScope
	admission    OutputAdmission
	operationID  receivecontract.OperationID
	operation    *getOutputOperation
	contentReady chan struct{}
	paths        *receiverContentPaths
	authority    getOutputAuthority
	displayRoot  string
}

func (a *runner) prepareGetOutput(
	ctx context.Context,
	request preparedRequest,
	observation getObservation,
) (getOutputPreparation, stepOutcome) {
	outputRoot := request.outDir
	// Starting the command binds an existing container or preflights a missing
	// creatable one before connecting. Operation identity is resolved later,
	// after selection is frozen, and deferred destinations materialize and
	// certify immediately before creating operation state.
	factory := a.getOutputFactory
	if factory == nil {
		return getOutputPreparation{}, observation.fail(stepInvalidRequest, ErrMissingOutputFactory)
	}
	capability := request.link
	if request.session != nil {
		capability = request.session.request.Capability
	}
	scope := receivecontract.NewRecoveryScope(capability)
	authority, err := factory.NewOutputAuthority(getOutputAuthorityConfig{
		RecoveryScope: scope,
		Diagnostics:   observation.control.Diagnostics,
	})
	if err != nil {
		if authority != nil {
			observation.recordOutputCleanup(authority.Close())
		}
		return getOutputPreparation{}, observation.fail(stepLocalFailure, err)
	}
	if authority == nil {
		return getOutputPreparation{}, observation.fail(stepLocalFailure, errGetOutputAdapterContract)
	}
	if err := authority.PrepareDestination(ctx); err != nil {
		observation.recordOutputCleanup(authority.Close())
		return getOutputPreparation{}, observation.failDestination(stepLocalFailure, outputRoot, err)
	}
	return getOutputPreparation{
		scope: scope, authority: authority, displayRoot: outputRoot,
		operation: new(getOutputOperation), admission: request.admission, operationID: request.operationID,
		contentReady: make(chan struct{}), paths: newReceiverContentPaths(observation),
	}, stepReady
}

type getReceiverRecovery struct {
	owner       *relayset.ReceiverRecovery
	config      relayset.ReceiverConfig
	observation getObservation
}

func (a *runner) connectGetReceiver(ctx context.Context, request preparedRequest, hasRetainedOperation bool, observation getObservation) (*getReceiverSession, stepOutcome) {
	return a.connectGetReceiverWithProgress(ctx, request, hasRetainedOperation, observation, nil)
}

func (a *runner) connectGetReceiverWithProgress(
	ctx context.Context,
	request preparedRequest,
	hasRetainedOperation bool,
	observation getObservation,
	catalogProgress receiversession.CatalogScanProgressObserver,
) (*getReceiverSession, stepOutcome) {
	options := a.receiverRecoveryOptions
	options.WaitTimeout = request.waitTimeout
	options.Observe = observation.receiverRecovery
	options.Diagnostics = observation.control.Diagnostics
	owner, err := relayset.NewReceiverRecovery(options)
	if err != nil {
		return nil, observation.fail(stepLocalFailure, err)
	}
	// Keep the capability's original candidate scope independent of the
	// directory snapshot available when this join was admitted.
	capability := request.link
	if a.resolvedRelays != nil {
		capability.Relays = a.resolvedRelays
	}
	recovery := &getReceiverRecovery{
		owner:       owner,
		observation: observation,
		config: relayset.ReceiverConfig{
			Discovery: a.discovery,
			Dial:      a.receiverDial,
			Receiver: liveshare.ReceiverConfig{
				Capacity:                          a.receiveCapacity,
				Capability:                        capability,
				ContentRoutePolicy:                receiverRoutePolicy(request.connectivity),
				CatalogProgress:                   catalogProgress,
				CatalogDiagnostics:                observation.control.Diagnostics,
				PeerControls:                      v2signal.ReceiverControlValidator{},
				ProtocolObservations:              observation.protocolObservations(),
				LaneSettlementObservationCapacity: observation.laneSettlementObservationCapacity(),
			},
			DialOptions: relayv2.DialOptions{LifecycleObservationCapacity: observation.relayObservationCapacity()},
			Connected: func(connection relayset.ReceiverConnection) {
				if source, ok := connection.(relayObservationSource); ok {
					observation.registerRelayConnection(source)
				}
				observation.relayConnected(connection.Endpoint())
			},
		},
	}
	connect := owner.Join
	if hasRetainedOperation {
		connect = owner.Rejoin
	}
	session, err := recovery.open(ctx, connect)
	if err != nil {
		if errors.Is(err, relayset.ErrReceiverDescriptorAuthentication) {
			// Every resolved route rejected an unproven capability at descriptor
			// AEAD authentication. Settle both class and code here so usage exit
			// code and failure vocabulary always stay aligned, while Rejoin keeps
			// retries of already-opened operations on the retryable network path.
			return nil, observation.failCode(stepInvalidRequest, FailureCapabilityInvalid, err)
		}
		return nil, observation.fail(stepNetworkFailure, err)
	}
	return session, stepReady
}

func (recovery *getReceiverRecovery) replace(ctx context.Context) (*getReceiverSession, error) {
	return recovery.open(ctx, recovery.owner.Replace)
}

func (recovery *getReceiverRecovery) open(ctx context.Context, connect func(context.Context, relayset.ReceiverConfig) (*relayset.Receiver, error)) (*getReceiverSession, error) {
	set, err := connect(ctx, recovery.config)
	if err != nil {
		return nil, err
	}
	runtime, connection, err := set.WaitReady(ctx)
	if err != nil {
		set.Close()
		return nil, err
	}
	recovery.observation.registerLaneSet(runtime.LaneSet())
	return &getReceiverSession{relays: set, connection: connection, runtime: runtime, recovery: recovery}, nil
}

type getReceiverSession struct {
	recovery   *getReceiverRecovery
	relays     *relayset.Receiver
	connection relayset.ReceiverConnection
	prepared   *liveshare.PreparedReceiver
	runtime    *receiversession.Runtime
}

func (session *getReceiverSession) Close() {
	if session == nil {
		return
	}
	if session.relays != nil {
		session.relays.Close()
		return
	}
	if session.runtime != nil {
		session.runtime.Close()
	}
	if session.prepared != nil {
		session.prepared.Close()
	}
	if session.connection != nil {
		_ = session.connection.Close()
	}
}

type getTransferExecution struct {
	contentReady chan struct{}
	paths        *receiverContentPaths
	runtime      *receiversession.Runtime
	admission    *receiverContentAdmission
	peer         *activeReceiverPeer
	localStop    *receiverLocalStop
	closeOnce    sync.Once
	settleOnce   sync.Once
}

// The immutable transfer plan belongs to the operation, while each execution
// owns only one protocol generation. Recovery never copies mutable job state.
type getTransferPlan struct {
	operation           getOutputOperation
	destination         string
	destinationAdjusted bool
	job                 *transfer.TransferJob
}

func (execution *getTransferExecution) Close() {
	execution.CloseWithReason(ReceiverLocalStopCaller)
}

func (execution *getTransferExecution) CloseWithReason(reason ReceiverLocalStopReason) {
	if execution == nil {
		return
	}
	execution.closeOnce.Do(func() {
		if execution.peer != nil {
			execution.peer.CloseWithReason(reason)
		}
		execution.SettleAdmission()
	})
}

func (execution *getTransferExecution) SettleAdmission() {
	if execution == nil {
		return
	}
	execution.settleOnce.Do(func() {
		execution.admission.Close()
		execution.admission.Wait()
	})
}

func (a *runner) prepareGetConnectivity(ctx context.Context, request preparedRequest, output getOutputPreparation, runtime *receiversession.Runtime, observation getObservation, options receiverPeerOptions) (*getTransferExecution, stepOutcome) {
	connectivity := request.connectivity
	var relaySuspension receiverContentSuspension
	if connectivity.allowsRelay() {
		laneID, laneEpoch := runtime.LaneIdentity()
		var err error
		relaySuspension, err = runtime.LaneSet().SuspendContent(
			transferlanes.Identity{ID: laneID, Epoch: laneEpoch},
		)
		if err != nil {
			return nil, observation.fail(stepLocalFailure, err)
		}
	}
	contentReady := output.contentReady
	if contentReady == nil {
		contentReady = make(chan struct{})
	}
	paths := output.paths
	if paths == nil {
		paths = newReceiverContentPaths(observation)
	}
	observation.session = runtime.ProtocolSessionID()
	observation.paths = paths
	localStop := &receiverLocalStop{}
	admission, err := newReceiverContentAdmission(
		connectivity,
		relaySuspension,
		receiverAdmissionHooks{
			claimGate: contentReady,
			onClaim:   observation.relayContentClaimed,
			onDecision: func(decision receiverAdmissionDecision) {
				recordReceiverAdmissionDecision(decision, runtime, observation, localStop)
			},
		},
	)
	if err != nil {
		return nil, observation.fail(stepLocalFailure, err)
	}
	execution := &getTransferExecution{
		runtime: runtime, admission: admission, contentReady: contentReady, paths: paths,
		localStop: localStop,
	}
	observePeer := func(signal receiverPeerSignal) {
		if observeErr := admission.ObservePeer(signal); observeErr != nil {
			observation.warning(observeErr)
			localStop.record(ReceiverLocalStopOutputAdmission)
			runtime.Close()
		}
	}
	peer, err := beginReceiverConnectivity(
		connectivity,
		func() *activeReceiverPeer {
			options.demand = peerset.BrowseDemand
			select {
			case <-contentReady:
				options.demand = peerset.ContentDemand
			default:
			}
			return a.startReceiverPeer(ctx, runtime, observation, observePeer, localStop, connectivity.peer, options)
		},
		admission.AdmitRelay,
	)
	execution.peer = peer
	if err != nil {
		if errors.Is(err, errReceiverP2PPathUnavailable) {
			observation.failCode(stepNetworkFailure, FailurePeerNegotiation, err)
			execution.CloseWithReason(ReceiverLocalStopRuntimeSessionFailure)
			return nil, stepNetworkFailure
		}
		observation.fail(stepInvalidRequest, err)
		execution.CloseWithReason(ReceiverLocalStopCaller)
		return nil, stepInvalidRequest
	}
	return execution, stepReady
}

type getTransferDependencies interface {
	getShapeResolver
	NewTransferJob(transfer.ReceiveIntent, transfer.TransferJobID, transfer.DirectTreeMaterializer, diagnostics.Sink) (*transfer.TransferJob, error)
}

func (a *runner) finishGetTransfer(ctx context.Context, request preparedRequest, output getOutputPreparation, dependencies getTransferDependencies, execution *getTransferExecution, observation getObservation) (*getTransferPlan, stepOutcome) {
	job, operation, destination, adjusted, code := a.buildGetTransferJob(
		ctx, execution.runtime, output, request.selection, observation, dependencies,
	)
	if code != stepReady {
		return nil, code
	}
	// Lane timing may queue relay admission while shape and destination authority
	// are being resolved. Releasing this separate gate only after the immutable
	// operation and job exist prevents any content request from outrunning them.
	if observation.metrics != nil {
		observation.metrics.Activate(fmt.Sprintf("%x", job.JobID().Bytes()))
	}
	execution.paths.setTransfer(job.ReceiveIntent().OperationID(), job.JobID())
	close(execution.contentReady)
	return &getTransferPlan{operation: operation, destination: destination, destinationAdjusted: adjusted, job: job}, stepReady
}

func (a *runner) buildGetTransferJob(
	ctx context.Context,
	runtime *receiversession.Runtime,
	output getOutputPreparation,
	rules transfer.SelectionRules,
	observation getObservation,
	overrides ...getTransferDependencies,
) (*transfer.TransferJob, getOutputOperation, string, bool, stepOutcome) {
	selection, err := transfer.NewSelectionSpec(
		runtime.Descriptor().ShareInstance(), runtime.Descriptor().SyntheticRoot(), rules,
	)
	if err != nil {
		return nil, getOutputOperation{}, "", false, observation.fail(stepLocalFailure, err)
	}
	var dependencies getTransferDependencies = runtime
	if len(overrides) != 0 {
		dependencies = overrides[0]
	}
	admission, err := acquireGetOutputOperation(ctx, output, dependencies, selection)
	if err != nil {
		if sessionID := currentProtocolSessionID(dependencies, runtime); !sessionID.IsZero() {
			observation.session = sessionID
		}
		return nil, getOutputOperation{}, "", false, reportGetOutputAdmissionFailure(observation, output.displayRoot, err)
	}
	destination, adjusted, err := getOperationDestination(output.displayRoot, admission.operation)
	if err != nil {
		return nil, getOutputOperation{}, "", false, reportGetOutputAdmissionFailure(observation, output.displayRoot, err)
	}
	var identity [receivecontract.StableIdentityBytes]byte
	_, err = io.ReadFull(a.control.Random, identity[:])
	if err != nil {
		return nil, getOutputOperation{}, "", false, observation.fail(stepLocalFailure, err)
	}
	jobID, err := transfer.TransferJobIDFromBytes(identity[:])
	if err != nil {
		return nil, getOutputOperation{}, "", false, observation.fail(stepLocalFailure, err)
	}
	job, err := dependencies.NewTransferJob(
		admission.operation.Intent,
		jobID,
		getOperationMaterializer{operation: admission.operation},
		observation.control.Diagnostics,
	)
	if err != nil {
		return nil, getOutputOperation{}, "", false, observation.fail(stepLocalFailure, err)
	}
	return job, admission.operation, destination, adjusted, stepReady
}

func acquireGetOutputOperation(
	ctx context.Context,
	output getOutputPreparation,
	dependencies getTransferDependencies,
	selection transfer.SelectionSpec,
) (getOutputAdmission, error) {
	if output.operation != nil && output.operation.Valid() {
		if output.operation.Intent.SelectionSpec().Digest() != selection.Digest() {
			return getOutputAdmission{}, transfer.ErrInvalidOutputBinding
		}
		return getOutputAdmission{operation: *output.operation}, nil
	}
	admission, err := resolveGetOutputOperation(
		ctx, output.authority, dependencies, selection, output.admission, output.operationID,
	)
	if err != nil {
		return getOutputAdmission{}, err
	}
	if output.operation != nil {
		*output.operation = admission.operation
	}
	return admission, nil
}

type getShapeResolver interface {
	ResolveOrdinaryOutputShape(
		context.Context,
		transfer.SelectionSpec,
		ordinaryoutput.ShapeProbeBudget,
	) (ordinaryoutput.ShapeDecision, error)
}

type getOutputAdmission struct {
	operation getOutputOperation
	lookup    getOutputLookupKind
}

func getOperationDestination(displayRoot string, operation getOutputOperation) (string, bool, error) {
	if !operation.Valid() {
		return "", false, errGetOutputReservationContract
	}
	if operation.Destination != "" {
		return operation.Destination, operation.DestinationAdjusted, nil
	}
	return displayRoot, operation.DestinationAdjusted, nil
}

func resolveGetOutputOperation(
	ctx context.Context,
	authority getOutputAuthority,
	resolver getShapeResolver,
	selection transfer.SelectionSpec,
	policy OutputAdmission,
	operationID receivecontract.OperationID,
) (getOutputAdmission, error) {
	if ctx == nil || authority == nil || resolver == nil || selection.IsZero() {
		return getOutputAdmission{}, errGetOutputReservationContract
	}
	selector := receivecontract.AutomaticOperation()
	if policy == OutputRedownload {
		selector = receivecontract.RedownloadOperation()
	}
	if !operationID.IsZero() {
		if policy != OutputResumeExisting {
			return getOutputAdmission{}, errGetOutputReservationContract
		}
		selector, _ = receivecontract.SelectOperationID(operationID)
	}
	lookup, err := authority.SelectOperation(ctx, selection, selector)
	if err != nil {
		return getOutputAdmission{}, err
	}
	if !lookup.Valid() {
		return getOutputAdmission{}, errGetOutputReservationContract
	}
	var operation getOutputOperation
	switch lookup.Kind {
	case getOutputLookupNotFound:
		if selector.Kind() != receivecontract.OperationByID {
			return getOutputAdmission{}, errGetOutputReservationContract
		}
		return getOutputAdmission{}, ErrRetainedOutputMissing
	case getOutputLookupCreateReady:
		if policy == OutputResumeExisting {
			return getOutputAdmission{}, ErrRetainedOutputMissing
		}
		operation, err = createGetOutputOperation(ctx, lookup.Reservation, resolver, selection)
		if err != nil {
			return getOutputAdmission{}, err
		}
	case getOutputLookupReopened:
		operation = lookup.Operation
	case getOutputLookupAlreadyRunning:
		return getOutputAdmission{}, joinAlreadyRunningBlockingOp(lookup.BlockingOperation)
	case getOutputLookupNeedsAttention:
		return getOutputAdmission{}, errors.Join(
			errGetOutputOperationNeedsAttention,
			&output.AttentionError{Reason: lookup.Attention, Operation: lookup.BlockingOperation},
		)
	case getOutputLookupAmbiguous:
		return getOutputAdmission{}, errGetOutputOperationAmbiguous
	default:
		return getOutputAdmission{}, errGetOutputReservationContract
	}
	if !operation.Valid() {
		return getOutputAdmission{}, errGetOutputReservationContract
	}
	reservation, direct := operation.Intent.MaterializationPlan().DestinationReservation()
	if !direct || reservation.IsZero() {
		return getOutputAdmission{}, errGetOutputReservationContract
	}
	return getOutputAdmission{
		operation: operation, lookup: lookup.Kind,
	}, nil
}

func createGetOutputOperation(
	ctx context.Context,
	reservation output.Reservation,
	resolver getShapeResolver,
	selection transfer.SelectionSpec,
) (getOutputOperation, error) {
	decision, err := resolver.ResolveOrdinaryOutputShape(
		ctx, selection, ordinaryoutput.DefaultShapeProbeBudgetV1,
	)
	if err != nil {
		return getOutputOperation{}, err
	}
	artifact, err := transfer.MaterializeOrdinaryOutputShape(decision)
	if err != nil {
		return getOutputOperation{}, err
	}
	operation, err := reservation.Create(ctx, artifact)
	if err == nil {
		return operation, nil
	}
	switch {
	case errors.Is(err, output.ErrOperationAlreadyRunning):
		var blocking receivecontract.OperationID
		if running, ok := errors.AsType[*output.AlreadyRunningError](err); ok && running != nil {
			blocking = running.Operation
		}
		return getOutputOperation{}, joinAlreadyRunningBlockingOp(blocking)
	case errors.Is(err, output.ErrOperationAmbiguous):
		return getOutputOperation{}, errGetOutputOperationAmbiguous
	default:
		if attention, ok := errors.AsType[*output.AttentionError](err); ok && attention != nil {
			return getOutputOperation{}, errors.Join(errGetOutputOperationNeedsAttention, attention)
		}
		return getOutputOperation{}, err
	}
}

func joinAlreadyRunningBlockingOp(blocking receivecontract.OperationID) error {
	if !blocking.IsZero() {
		return errors.Join(
			errGetOutputOperationAlreadyRunning,
			&output.AlreadyRunningError{Operation: blocking},
		)
	}
	return errGetOutputOperationAlreadyRunning
}

func currentProtocolSessionID(
	dependencies getTransferDependencies,
	runtime *receiversession.Runtime,
) protocolsession.ProtocolSessionID {
	if provider, ok := dependencies.(transfer.SessionIdentity); ok && provider != nil {
		if id := provider.ProtocolSessionID(); !id.IsZero() {
			return id
		}
	}
	if runtime != nil {
		return runtime.ProtocolSessionID()
	}
	return protocolsession.ProtocolSessionID{}
}

func reportGetOutputAdmissionFailure(observation getObservation, displayRoot string, err error) stepOutcome {
	if unmatched, ok := errors.AsType[*ordinaryoutput.UnmatchedSelectionError](err); ok && unmatched != nil {
		if observation.control.Diagnostics.Enabled() {
			record := diagnostics.New("receive.selection_unmatched", diagnostics.Fields{
				"missing_selection_count": diagnostics.Uint(uint64(len(unmatched.MissingSelections()))),
			})
			if !observation.session.IsZero() {
				record = record.Correlate(diagnostics.Fields{
					"protocol_session_id": diagnostics.Identity(observation.session[:]),
				})
			}
			observation.control.Diagnostics.Emit(record)
		}
		return observation.failLocal(stepInvalidRequest, LocalSelectionMissing, err)
	}
	switch {
	case errors.Is(err, ErrRetainedOutputMissing):
		return observation.failCode(stepLocalFailure, FailureRetainedOutputMissing, err)
	case errors.Is(err, errGetOutputOperationAlreadyRunning):
		return observation.failCode(stepLocalFailure, FailureOutputOperationAlreadyRunning, err)
	case errors.Is(err, errGetOutputOperationNeedsAttention):
		return observation.failCode(stepLocalFailure, FailureOutputNeedsAttention, err)
	case errors.Is(err, errGetOutputOperationAmbiguous):
		return observation.failCode(stepLocalFailure, FailureOutputOwnership, err)
	case errors.Is(err, errGetOutputReservationContract), errors.Is(err, errGetOutputAdapterContract):
		return observation.failCode(stepLocalFailure, FailureOutputContract, err)
	default:
		if boundary, ok := errors.AsType[*transferfault.BoundaryError](err); ok && boundary != nil {
			if boundary.Fault().SourceChanged() {
				return observation.failFault(stepSourceDrift, boundary.Fault(), err)
			}
			if isTerminalSessionFault(boundary.Fault()) {
				return observation.fail(stepNetworkFailure, err)
			}
		}
		// Continuation reconnect replay surfaces raw ErrDirectoryStale outside a
		// BoundaryError; normalize it to CatalogDirectoryStale so preparation
		// preserves source-drift classification across every catalog path.
		if errors.Is(err, catalog.ErrDirectoryStale) {
			if fault, faultErr := transferfault.NewCatalog(
				transferfault.ScopeDirectoryLocal,
				transferfault.CatalogDirectoryStale,
			); faultErr == nil {
				return observation.failFault(stepSourceDrift, fault, err)
			}
		}
		if diag, ok := output.FindDiagnostic(err); ok && diag.Stage == output.FailureDestinationBinding {
			return observation.failDestination(stepLocalFailure, displayRoot, err)
		}
		return observation.fail(stepLocalFailure, err)
	}
}
func receiverRoutePolicy(plan receiverConnectivityPlan) transferlanes.ContentRoutePolicy {
	switch plan.peer {
	case receiverPeerRequired:
		return transferlanes.ContentRouteDirectOnly
	case receiverPeerDisabled:
		return transferlanes.ContentRouteRelayOnly
	default:
		return transferlanes.ContentRouteAll
	}
}
