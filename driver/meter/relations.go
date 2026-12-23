package meter

import (
	"sort"

	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

// Relations returns the graph relations of the publication's link claims: the
// site to each of its grid connections and a grid connection to its meter. Both
// are operator configuration. A claim made by two readings is stated once.
func (p Publication) Relations() []semreg.RelationInstance {
	var out []semreg.RelationInstance
	stated := map[semreg.RelationKey]bool{}
	for _, claim := range p.Links {
		relation := semreg.RelationInstance{
			Definition: semreg.PackElement(claim.Key.Type), From: claim.Key.From.ID, To: claim.Key.To.ID,
			State: semreg.LinkQualified, BasisClass: semreg.RelationConfiguration, Basis: claim.Basis, Revision: "1",
		}
		key := semreg.RelationKey{Definition: relation.Definition, From: relation.From, To: relation.To}
		if stated[key] {
			continue
		}
		stated[key] = true
		digest := digestOf(string(claim.Key.Type.ID), string(relation.From), string(relation.To))
		relation.Origin = semreg.OriginRef{OriginID: semreg.OriginID("origin:meter-configuration:" + string(digest)[len("sha256:"):]),
			Kind: semreg.OriginOperator, Evidence: claim.Basis}
		out = append(out, relation)
	}
	order := func(r semreg.RelationInstance) string {
		return string(r.Definition.ID) + "\x00" + string(r.From) + "\x00" + string(r.To)
	}
	sort.Slice(out, func(i, j int) bool { return order(out[i]) < order(out[j]) })
	return out
}
