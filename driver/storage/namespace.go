package storage

import (
	"sort"

	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// Members lists every native value the producer retained for the driver
// namespace, in key order: the values that have no element of the pack, and
// the native value beside each fact. It sends no request.
func (p *Publisher) Members() []Member {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]Member, 0, len(p.members))
	for key, native := range p.members {
		out = append(out, Member{Key: key, Native: native})
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i].Key, out[j].Key
		if a.Node != b.Node {
			return a.Node < b.Node
		}
		return a.Local < b.Local
	})
	return out
}

// CurrentGrowattMember reads a value from the latest published Growatt acquisition.
// Previously retained values remain available through Members.
func (p *Publisher) CurrentGrowattMember(key driver.MemberKey) (Native, bool) {
	current := p.growattCurrent.Load()
	if current == nil {
		return Native{}, false
	}
	native, ok := (*current)[key]
	return native, ok
}
