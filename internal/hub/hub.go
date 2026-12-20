// Package hub fans live events out to the dashboards watching an organisation.
package hub

import "sync"

// Event is sent to live subscribers as JSON.
type Event struct {
	Type string `json:"type"` // "position" or "alert"
	Data any    `json:"data"`
}

// Envelope carries an event between replicas.
type Envelope struct {
	OrgID string `json:"orgId"`
	Event Event  `json:"event"`
}

type Hub struct {
	mu   sync.RWMutex
	subs map[string]map[chan Event]struct{} // org id → subscribers
}

func New() *Hub { return &Hub{subs: map[string]map[chan Event]struct{}{}} }

// Subscribe returns a channel of the org's events and a function to stop.
// A subscriber that falls behind loses events rather than slowing ingestion.
func (h *Hub) Subscribe(orgID string) (<-chan Event, func()) {
	ch := make(chan Event, 256)
	h.mu.Lock()
	if h.subs[orgID] == nil {
		h.subs[orgID] = map[chan Event]struct{}{}
	}
	h.subs[orgID][ch] = struct{}{}
	h.mu.Unlock()

	var once sync.Once
	return ch, func() {
		once.Do(func() {
			h.mu.Lock()
			delete(h.subs[orgID], ch)
			if len(h.subs[orgID]) == 0 {
				delete(h.subs, orgID)
			}
			h.mu.Unlock()
			close(ch)
		})
	}
}

// Publish delivers e to the org's subscribers only.
func (h *Hub) Publish(orgID string, e Event) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for ch := range h.subs[orgID] {
		select {
		case ch <- e:
		default: // slow consumer: drop
		}
	}
}

func (h *Hub) Subscribers(orgID string) int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.subs[orgID])
}
