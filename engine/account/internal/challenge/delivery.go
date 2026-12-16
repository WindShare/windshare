package challenge

// Expiry and consumption can remove the usable ID without starting a new
// delivery. Its revision still distinguishes that step from a later resend.
type DeliveryKey struct {
	Revision uint64
	id       string
}

func (d Descriptor) DeliveryKey(retired uint64) DeliveryKey {
	key := DeliveryKey{Revision: max(retired, d.DeliveryRevision)}
	if d.IsDelivery() && d.DeliveryRevision > retired {
		key.id = d.ID
	}
	return key
}

func (k DeliveryKey) HasDelivery() bool { return k.id != "" }

// The authority orders accepted sends independently of device and profile
// changes. Consumption or rejection wins a tie with a delayed response.
func (k DeliveryKey) Supersedes(other DeliveryKey) bool {
	if k.Revision != other.Revision {
		return k.Revision > other.Revision
	}
	return !k.HasDelivery() && other.HasDelivery()
}

// A confirmed send can race a second writer between the original read and
// the failed commit. Only its exact identity establishes publication. An
// older or conflicting saved delivery cannot replace the session's code.
func (k DeliveryKey) RetainOver(stored DeliveryKey) bool {
	return k.Supersedes(stored) ||
		k.Revision == stored.Revision && stored.HasDelivery() && k != stored
}
