package output

type AttentionReason string

const (
	AttentionNone        AttentionReason = ""
	AttentionDestination AttentionReason = "destination-ownership-unknown"
	AttentionRegistry    AttentionReason = "registry-ownership-unknown"
	AttentionLease       AttentionReason = "lease-ownership-unknown"
	AttentionOperation   AttentionReason = "operation-ownership-unknown"
	AttentionCleanup     AttentionReason = "cleanup-uncertain"
	AttentionUnclaimed   AttentionReason = "stage-ownership-unknown"
)

func (reason AttentionReason) IsCleanup() bool {
	return reason == AttentionCleanup || reason == AttentionUnclaimed
}

func (reason AttentionReason) Valid() bool {
	switch reason {
	case AttentionDestination, AttentionRegistry, AttentionLease, AttentionOperation, AttentionCleanup, AttentionUnclaimed:
		return true
	default:
		return false
	}
}
