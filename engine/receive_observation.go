package engine

import "github.com/windshare/windshare/engine/internal/receive"

type ReceiveGenerationChanged = receive.GenerationChanged
type ReceiveAdmissionObserved = receive.AdmissionObserved
type ReceiveAdmissionTrigger = receive.AdmissionTrigger
type ReceiveAdmissionTerminalOwner = receive.AdmissionTerminalOwner
type ReceiveLocalStopReason = receive.ReceiverLocalStopReason
type ReceiveContentPath = receive.ContentPath

const (
	ReceiveFailureInvalidInput                  = receive.FailureInvalidInput
	ReceiveFailureCapabilityInvalid             = receive.FailureCapabilityInvalid
	ReceiveFailureOutputContract                = receive.FailureOutputContract
	ReceiveFailureOutputOperationAlreadyRunning = receive.FailureOutputOperationAlreadyRunning
	ReceiveFailureOutputNeedsAttention          = receive.FailureOutputNeedsAttention
	ReceiveFailureOutputOwnership               = receive.FailureOutputOwnership
	ReceiveFailureRetainedOutputMissing         = receive.FailureRetainedOutputMissing
	ReceiveFailurePeerConfiguration             = receive.FailurePeerConfiguration
	ReceiveFailurePeerNegotiation               = receive.FailurePeerNegotiation
	ReceiveFailurePeerSessionProtocol           = receive.FailurePeerSessionProtocol
	ReceiveFailurePeerSignaling                 = receive.FailurePeerSignaling
	ReceiveFailurePeerStopped                   = receive.FailurePeerStopped
	ReceiveFailureShareStopped                  = receive.FailureShareStopped
	ReceiveFailureUnexpected                    = receive.FailureUnexpected

	ReceiveLocalStopNone                  = receive.ReceiverLocalStopNone
	ReceiveLocalStopCaller                = receive.ReceiverLocalStopCaller
	ReceiveLocalStopOutputAdmission       = receive.ReceiverLocalStopOutputAdmission
	ReceiveLocalStopRuntimeSessionFailure = receive.ReceiverLocalStopRuntimeSessionFailure
	ReceiveLocalStopNormalCompletion      = receive.ReceiverLocalStopNormalCompletion

	ReceiveContentPathRelay          = receive.ContentPathRelay
	ReceiveContentPathDirect         = receive.ContentPathDirect
	ReceiveContentPathDirectAndRelay = receive.ContentPathDirectAndRelay

	ReceiveObservationRelay           = receive.ObservationRelay
	ReceiveObservationWebRTC          = receive.ObservationWebRTC
	ReceiveObservationLane            = receive.ObservationLane
	ReceiveObservationNative          = receive.ObservationNative
	ReceiveObservationProtocol        = receive.ObservationProtocol
	ReceiveObservationPeerTermination = receive.ObservationPeerTermination
	ReceiveObservationPeerDiagnostic  = receive.ObservationPeerDiagnostic
)
