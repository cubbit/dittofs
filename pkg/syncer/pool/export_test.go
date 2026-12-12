package pool

import "github.com/cubbit/dittofs/pkg/syncer"

// RegisterNoStore registers a store under name with no Store behind it, both
// probes on. The registry makes no Store call, so its tests need none.
func RegisterNoStore(s syncer.Syncer, name string) (syncer.StoreID, error) {
	return s.(*pool).register(name, nil, syncer.ProbeKey{}, syncer.Probes{PutProbe: true, GetProbe: true})
}
