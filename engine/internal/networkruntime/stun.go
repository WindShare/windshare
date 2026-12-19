package networkruntime

import (
	"github.com/windshare/windshare/connectivity/icepolicy"
	"github.com/windshare/windshare/core/nodedirectory"
)

func (r *Runtime) ICEPool() icepolicy.ICEEndpointPool {
	var payload nodedirectory.Payload
	if r.directory != nil {
		if snapshot, usable := r.directory.Snapshot(); usable {
			payload = snapshot.Payload()
		}
	}
	pool := icepolicy.DirectoryPool(payload)
	if _, allowed := r.communitySettings(r.ctx); allowed {
		pool = pool.WithCommunity(r.community.STUN(r.generation()))
	}
	return pool
}
