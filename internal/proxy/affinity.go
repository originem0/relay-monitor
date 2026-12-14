package proxy

import (
	"sync"
	"time"

	"relay-monitor/internal/store"
)

type rememberedResponse struct {
	owner   store.ResponseOwner
	expires time.Time
}

// Persistence is available in the server. A bounded memory-only proxy uses the
// same fail-closed continuation semantics when an old entry has been evicted.
type responseOwners struct {
	store   *store.Store
	mu      sync.Mutex
	entries map[string]rememberedResponse
}

func (o *responseOwners) lookup(id string) (store.ResponseOwner, bool, error) {
	if o.store != nil {
		return o.store.ResponseOwner(id)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	r, ok := o.entries[id]
	return r.owner, ok && !r.expires.Before(time.Now()) && r.owner.ProviderID != 0, nil
}

func (o *responseOwners) remember(id string, owner store.ResponseOwner) error {
	if len(id) == 0 || len(id) > 512 {
		return nil
	}
	if o.store != nil {
		return o.store.RememberResponse(id, owner)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.entries == nil {
		o.entries = make(map[string]rememberedResponse)
	}
	if old, ok := o.entries[id]; ok && old.expires.After(time.Now()) && old.owner != owner {
		owner = store.ResponseOwner{}
	}
	if len(o.entries) >= 4096 {
		for k, v := range o.entries {
			if v.expires.Before(time.Now()) {
				delete(o.entries, k)
			}
		}
		if len(o.entries) >= 4096 {
			for k := range o.entries {
				delete(o.entries, k)
				break
			}
		}
	}
	o.entries[id] = rememberedResponse{owner: owner, expires: time.Now().Add(30 * 24 * time.Hour)}
	return nil
}

func (o *responseOwners) forget(id string) error {
	if o.store != nil {
		return o.store.ForgetResponse(id)
	}
	o.mu.Lock()
	delete(o.entries, id)
	o.mu.Unlock()
	return nil
}
