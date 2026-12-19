package receivecontract

// DiscardPolicy limits the progress that may be lost when retiring an operation.
// Neither policy grants ownership of files or bypasses an active receiver.
type DiscardPolicy string

const (
	DiscardIfNoProgress      DiscardPolicy = "if_no_progress"
	DiscardAllowProgressLoss DiscardPolicy = "allow_progress_loss"
)

func (p DiscardPolicy) Valid() bool {
	return p == DiscardIfNoProgress || p == DiscardAllowProgressLoss
}
